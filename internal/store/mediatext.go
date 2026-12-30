package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
)

// Media understanding (version 4). The bridge downloads attachments; the
// media worker (a separate, offline service) turns each saved attachment
// into something Claude can read: a transcript for voice notes, audio and
// video, the text of a document, and small preview images for photos,
// stickers, video frames and document pages. The read connector serves
// those results and never touches the original files.

// MediaKinds are the message kinds that carry an attachment.
var MediaKinds = []string{"image", "video", "gif", "video-note", "audio", "voice", "document", "sticker"}

func mediaKindsSQL() string {
	return "('" + strings.Join(MediaKinds, "','") + "')"
}

// MediaWork is one saved attachment for the media worker.
type MediaWork struct {
	Account  string
	ChatJID  string
	MsgID    string
	Kind     string
	Mime     string
	FileName string
	Path     string
	SHA256   string
	Size     int64
	TS       int64
}

// MediaText is the worker's result for one attachment.
type MediaText struct {
	Account     string   `json:"-"`
	ChatJID     string   `json:"-"`
	MsgID       string   `json:"-"`
	Status      string   `json:"status"`
	TextKind    string   `json:"text_kind,omitempty"`
	Text        string   `json:"-"`
	Language    string   `json:"language,omitempty"`
	DurationS   float64  `json:"duration_s,omitempty"`
	Pages       int      `json:"pages,omitempty"`
	Previews    []string `json:"-"`
	SourceSHA   string   `json:"-"`
	Engine      string   `json:"engine,omitempty"`
	ProcessedAt int64    `json:"-"`
}

const workCols = `m.account, m.chat_jid, m.msg_id, m.kind, coalesce(m.mime,''), coalesce(m.file_name,''),
	m.media_path, coalesce(m.media_sha256,''), coalesce(m.media_size,0), m.ts`

func scanWork(rows *sql.Rows) ([]MediaWork, error) {
	defer rows.Close()
	var out []MediaWork
	for rows.Next() {
		var w MediaWork
		if err := rows.Scan(&w.Account, &w.ChatJID, &w.MsgID, &w.Kind, &w.Mime, &w.FileName, &w.Path, &w.SHA256, &w.Size, &w.TS); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// NextMediaWork lists saved attachments the worker has not handled yet,
// newest first (what came in today matters more than the backlog).
func (s *Store) NextMediaWork(ctx context.Context, limit int) ([]MediaWork, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+workCols+` FROM messages m
		WHERE m.kind IN `+mediaKindsSQL()+` AND m.media_status LIKE 'saved%' AND m.media_path IS NOT NULL
		AND m.revoked_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM media_text t WHERE t.account = m.account AND t.chat_jid = m.chat_jid AND t.msg_id = m.msg_id)
		ORDER BY m.ts DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return scanWork(rows)
}

// MediaWorkFor returns one attachment, saved or not. ok is false when the
// message does not exist or carries no attachment.
func (s *Store) MediaWorkFor(ctx context.Context, account, chat, msgID string) (w MediaWork, status string, ok bool, err error) {
	var path sql.NullString
	err = s.DB.QueryRowContext(ctx, `SELECT m.account, m.chat_jid, m.msg_id, m.kind, coalesce(m.mime,''), coalesce(m.file_name,''),
		m.media_path, coalesce(m.media_sha256,''), coalesce(m.media_size,0), m.ts, coalesce(m.media_status,'')
		FROM messages m WHERE m.account = ? AND m.chat_jid = ? AND m.msg_id = ? AND m.kind IN `+mediaKindsSQL(),
		account, chat, msgID).Scan(&w.Account, &w.ChatJID, &w.MsgID, &w.Kind, &w.Mime, &w.FileName, &path, &w.SHA256, &w.Size, &w.TS, &status)
	if isNoRows(err) {
		return w, "", false, nil
	}
	if err != nil {
		return w, "", false, err
	}
	w.Path = path.String
	return w, status, true, nil
}

// SaveMediaText stores (or replaces) the worker's result.
func (s *Store) SaveMediaText(ctx context.Context, t MediaText) error {
	prev, _ := json.Marshal(t.Previews)
	if len(t.Previews) == 0 {
		prev = nil
	}
	if t.ProcessedAt == 0 {
		t.ProcessedAt = s.now()
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO media_text(account, chat_jid, msg_id, status, text_kind, text, language,
		duration_s, pages, previews, source_sha, engine, processed_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(account, chat_jid, msg_id) DO UPDATE SET status = excluded.status, text_kind = excluded.text_kind,
		text = excluded.text, language = excluded.language, duration_s = excluded.duration_s, pages = excluded.pages,
		previews = excluded.previews, source_sha = excluded.source_sha, engine = excluded.engine, processed_at = excluded.processed_at`,
		t.Account, t.ChatJID, t.MsgID, t.Status, nullStr(t.TextKind), nullStr(t.Text), nullStr(t.Language),
		nullFloat(t.DurationS), nullInt(int64(t.Pages)), nullBytes(prev), nullStr(t.SourceSHA), nullStr(t.Engine), t.ProcessedAt)
	return err
}

// ForgetMediaText removes a result so the worker handles the attachment again.
func (s *Store) ForgetMediaText(ctx context.Context, account, chat, msgID string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM media_text WHERE account = ? AND chat_jid = ? AND msg_id = ?`, account, chat, msgID)
	return err
}

// ResetMediaText drops results whose status starts with prefix, so the
// worker handles those attachments again. It returns how many.
func (s *Store) ResetMediaText(ctx context.Context, prefix string) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM media_text WHERE substr(status, 1, length(?)) = ?`, prefix, prefix)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// GetMediaText returns the worker's result, or nil when there is none yet.
func (s *Store) GetMediaText(ctx context.Context, account, chat, msgID string) (*MediaText, error) {
	if !s.HasMedia {
		return nil, nil
	}
	var t MediaText
	var kind, text, lang, prev, sha, engine sql.NullString
	var dur sql.NullFloat64
	var pages sql.NullInt64
	err := s.DB.QueryRowContext(ctx, `SELECT status, text_kind, text, language, duration_s, pages, previews, source_sha, engine, processed_at
		FROM media_text WHERE account = ? AND chat_jid = ? AND msg_id = ?`, account, chat, msgID).
		Scan(&t.Status, &kind, &text, &lang, &dur, &pages, &prev, &sha, &engine, &t.ProcessedAt)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.Account, t.ChatJID, t.MsgID = account, chat, msgID
	t.TextKind, t.Text, t.Language, t.SourceSHA, t.Engine = kind.String, text.String, lang.String, sha.String, engine.String
	t.DurationS, t.Pages = dur.Float64, int(pages.Int64)
	if prev.Valid {
		_ = json.Unmarshal([]byte(prev.String), &t.Previews)
	}
	return &t, nil
}

// PrioritizeDownload moves a still-queued download to the front of the
// bridge's queue. It reports whether a download was queued at all.
func (s *Store) PrioritizeDownload(ctx context.Context, account, chat, msgID string) (bool, error) {
	res, err := s.DB.ExecContext(ctx, `UPDATE media_jobs SET next_try = -1 WHERE account = ? AND chat_jid = ? AND msg_id = ?`,
		account, chat, msgID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// MediaItem is one attachment in a listing.
type MediaItem struct {
	Account    string
	ChatJID    string
	ChatName   string
	MsgID      string
	TS         int64
	FromMe     bool
	SenderName string
	Kind       string
	Mime       string
	FileName   string
	Caption    string
	Size       int64
	Download   string // media_status
	Status     string // media_text status, "" when not handled yet
	TextKind   string
	Text       string
	Pages      int
	DurationS  float64
	Previews   int
}

// MediaQuery selects attachments.
type MediaQuery struct {
	Accounts []string
	ChatJID  string
	Since    int64
	Before   int64
	Kinds    []string
	Limit    int
}

// ListMedia lists attachments, newest first.
func (s *Store) ListMedia(ctx context.Context, q MediaQuery) ([]MediaItem, error) {
	where := []string{"m.kind IN " + mediaKindsSQL(), "m.ts >= ?", "m.revoked_at IS NULL"}
	args := []any{q.Since}
	if q.Before > 0 {
		where = append(where, "m.ts < ?")
		args = append(args, q.Before)
	}
	if q.ChatJID != "" {
		where = append(where, "m.chat_jid = ?")
		args = append(args, q.ChatJID)
	} else {
		where = append(where, "m.chat_jid != 'status@broadcast'", "m.chat_jid NOT LIKE '%@newsletter'")
	}
	if len(q.Accounts) > 0 {
		where = append(where, "m.account IN (?"+strings.Repeat(",?", len(q.Accounts)-1)+")")
		for _, a := range q.Accounts {
			args = append(args, a)
		}
	}
	if len(q.Kinds) > 0 {
		where = append(where, "m.kind IN (?"+strings.Repeat(",?", len(q.Kinds)-1)+")")
		for _, k := range q.Kinds {
			args = append(args, k)
		}
	}
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	textCols := `'', '', '', 0, 0, NULL`
	join := ``
	if s.HasMedia {
		textCols = `coalesce(t.status,''), coalesce(t.text_kind,''), coalesce(t.text,''), coalesce(t.pages,0), coalesce(t.duration_s,0), t.previews`
		join = ` LEFT JOIN media_text t ON t.account = m.account AND t.chat_jid = m.chat_jid AND t.msg_id = m.msg_id`
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT m.account, m.chat_jid, coalesce(c.name, m.chat_name, ''), m.msg_id, m.ts, m.from_me,
		coalesce(m.sender_name,''), m.kind, coalesce(m.mime,''), coalesce(m.file_name,''), coalesce(m.body,''), coalesce(m.media_size,0),
		coalesce(m.media_status,''), `+textCols+`
		FROM messages m LEFT JOIN chats c ON c.account = m.account AND c.chat_jid = m.chat_jid`+join+`
		WHERE `+strings.Join(where, " AND ")+` ORDER BY m.ts DESC, m.rowid DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MediaItem
	for rows.Next() {
		var it MediaItem
		var fromMe int
		var prev sql.NullString
		if err := rows.Scan(&it.Account, &it.ChatJID, &it.ChatName, &it.MsgID, &it.TS, &fromMe, &it.SenderName, &it.Kind, &it.Mime,
			&it.FileName, &it.Caption, &it.Size, &it.Download, &it.Status, &it.TextKind, &it.Text, &it.Pages, &it.DurationS, &prev); err != nil {
			return nil, err
		}
		it.FromMe = fromMe == 1
		if prev.Valid {
			var p []string
			_ = json.Unmarshal([]byte(prev.String), &p)
			it.Previews = len(p)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// MediaBacklog counts attachments by state, for the status tool.
type MediaBacklog struct {
	Saved       int64 `json:"saved"`
	Downloading int64 `json:"waiting_to_download"`
	NotSaved    int64 `json:"not_saved"`
	Processed   int64 `json:"processed"`
	ToProcess   int64 `json:"waiting_to_process"`
	Failed      int64 `json:"processing_failed"`
}

// MediaCounts summarises attachments for one account.
func (s *Store) MediaCounts(ctx context.Context, account string) (MediaBacklog, error) {
	var b MediaBacklog
	err := s.DB.QueryRowContext(ctx, `SELECT
		coalesce(sum(media_status LIKE 'saved%'),0),
		coalesce(sum(media_status = 'pending'),0),
		coalesce(sum(media_status NOT LIKE 'saved%' AND media_status != 'pending'),0)
		FROM messages WHERE account = ? AND kind IN `+mediaKindsSQL()+` AND revoked_at IS NULL`, account).Scan(&b.Saved, &b.Downloading, &b.NotSaved)
	if err != nil || !s.HasMedia {
		return b, err
	}
	err = s.DB.QueryRowContext(ctx, `SELECT coalesce(sum(status NOT LIKE 'failed%'),0), coalesce(sum(status LIKE 'failed%'),0)
		FROM media_text WHERE account = ?`, account).Scan(&b.Processed, &b.Failed)
	b.ToProcess = b.Saved - b.Processed - b.Failed
	if b.ToProcess < 0 {
		b.ToProcess = 0
	}
	return b, err
}

func nullFloat(f float64) any {
	if f == 0 {
		return nil
	}
	return f
}

func nullBytes(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}
