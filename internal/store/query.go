package store

import (
	"context"
	"strings"
)

// LoggedMessage is a message as the read tools return it.
type LoggedMessage struct {
	Account    string `json:"account"`
	ChatJID    string `json:"chat"`
	ChatName   string `json:"chat_name,omitempty"`
	MsgID      string `json:"id"`
	TS         int64  `json:"ts"`
	FromMe     bool   `json:"from_me"`
	SenderName string `json:"sender,omitempty"`
	IsGroup    bool   `json:"group"`
	Kind       string `json:"kind"`
	Body       string `json:"text,omitempty"`
	QuotedText string `json:"quoting,omitempty"`
	FileName   string `json:"file,omitempty"`
	Media      string `json:"media,omitempty"` // saved, failed: ..., pending
	Edited     bool   `json:"edited,omitempty"`
	Deleted    bool   `json:"deleted,omitempty"`
	Imported   bool   `json:"imported,omitempty"`
	// From the media worker (schema 4): its status, and the transcript or
	// document text.
	Processed string `json:"-"`
	TextKind  string `json:"-"`
	MediaText string `json:"-"`
}

// MessageQuery selects messages.
type MessageQuery struct {
	Accounts      []string
	ChatJID       string
	Since         int64 // inclusive
	Before        int64 // exclusive; 0 means no upper bound
	IncludeGroups bool
	IncomingOnly  bool
	Text          string // full-text search
	Limit         int
	NewestFirst   bool
}

const msgCols = `m.account, m.chat_jid, coalesce(c.name, m.chat_name, ''), m.msg_id, m.ts, m.from_me,
	coalesce(m.sender_name, ''), m.is_group, m.kind, coalesce(m.body, ''), coalesce(m.quoted_text, ''),
	coalesce(m.file_name, ''), coalesce(m.media_status, ''), m.edited_at IS NOT NULL, m.revoked_at IS NOT NULL, m.imported`

// Messages returns messages matching q. Results come back oldest first
// unless NewestFirst is set.
func (s *Store) Messages(ctx context.Context, q MessageQuery) ([]LoggedMessage, error) {
	where := []string{"m.ts >= ?", "m.kind != 'undecryptable'"}
	args := []any{q.Since}
	from := `messages m LEFT JOIN chats c ON c.account = m.account AND c.chat_jid = m.chat_jid`
	cols := msgCols + `, '', '', ''`
	if s.HasMedia {
		cols = msgCols + `, coalesce(t.status,''), coalesce(t.text_kind,''), coalesce(t.text,'')`
		from += ` LEFT JOIN media_text t ON t.account = m.account AND t.chat_jid = m.chat_jid AND t.msg_id = m.msg_id`
	}
	if q.Text != "" {
		if s.HasFTS {
			// Message text, chat and sender names, and also what was said in
			// voice notes and written in documents.
			cond := "m.rowid IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)"
			args = append(args, ftsQuery(q.Text))
			if s.HasMediaFTS {
				cond = "(" + cond + " OR (m.account, m.chat_jid, m.msg_id) IN (SELECT mt.account, mt.chat_jid, mt.msg_id FROM media_fts JOIN media_text mt ON mt.rowid = media_fts.rowid WHERE media_fts MATCH ?))"
				args = append(args, ftsQuery(q.Text))
			}
			where = append(where, cond)
		} else {
			where = append(where, "(m.body LIKE ? OR m.chat_name LIKE ? OR m.sender_name LIKE ?)")
			like := "%" + q.Text + "%"
			args = append(args, like, like, like)
		}
	}
	if q.Before > 0 {
		where = append(where, "m.ts < ?")
		args = append(args, q.Before)
	}
	if q.ChatJID != "" {
		where = append(where, "m.chat_jid = ?")
		args = append(args, q.ChatJID)
	} else {
		// Status updates and channels are noise for "what came in".
		where = append(where, "m.chat_jid != 'status@broadcast'", "m.chat_jid NOT LIKE '%@newsletter'")
		if !q.IncludeGroups {
			where = append(where, "m.is_group = 0")
		}
	}
	if q.IncomingOnly {
		where = append(where, "m.from_me = 0")
	}
	if len(q.Accounts) > 0 {
		where = append(where, "m.account IN (?"+strings.Repeat(",?", len(q.Accounts)-1)+")")
		for _, a := range q.Accounts {
			args = append(args, a)
		}
	}
	limit := q.Limit
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	// Take the newest N, then present them in the requested order.
	sql := `SELECT ` + cols + ` FROM ` + from + ` WHERE ` + strings.Join(where, " AND ") +
		` ORDER BY m.ts DESC, m.rowid DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LoggedMessage
	for rows.Next() {
		var m LoggedMessage
		var fromMe, group, edited, deleted, imported int
		if err := rows.Scan(&m.Account, &m.ChatJID, &m.ChatName, &m.MsgID, &m.TS, &fromMe, &m.SenderName, &group,
			&m.Kind, &m.Body, &m.QuotedText, &m.FileName, &m.Media, &edited, &deleted, &imported,
			&m.Processed, &m.TextKind, &m.MediaText); err != nil {
			return nil, err
		}
		m.FromMe, m.IsGroup, m.Edited, m.Deleted, m.Imported = fromMe == 1, group == 1, edited == 1, deleted == 1, imported == 1
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !q.NewestFirst {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, nil
}

// ftsQuery turns free text into a safe FTS5 query: every word must appear
// (prefix match), and no FTS syntax from the input is interpreted.
func ftsQuery(text string) string {
	var parts []string
	for _, w := range strings.Fields(text) {
		w = strings.ReplaceAll(w, `"`, `""`)
		if w != "" {
			parts = append(parts, `"`+w+`"*`)
		}
	}
	return strings.Join(parts, " ")
}

// ChatsQuery lists chats.
type ChatsQuery struct {
	Accounts     []string
	NameContains string
	Limit        int
}

// ListChats returns chats with their read and reply state, most recent first.
func (s *Store) ListChats(ctx context.Context, q ChatsQuery) ([]ChatState, error) {
	where := []string{"c.kind IN ('direct', 'group')"}
	var args []any
	if q.NameContains != "" {
		where = append(where, "(c.name LIKE ? OR c.chat_jid LIKE ?)")
		like := "%" + q.NameContains + "%"
		args = append(args, like, like)
	}
	if len(q.Accounts) > 0 {
		where = append(where, "c.account IN (?"+strings.Repeat(",?", len(q.Accounts)-1)+")")
		for _, a := range q.Accounts {
			args = append(args, a)
		}
	}
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	args = append(args, limit)
	return s.chatStates(ctx, strings.Join(where, " AND "), args, true)
}

// LastHistorySync returns the time of the newest history-sync event, or 0.
func (s *Store) LastHistorySync(ctx context.Context) (int64, error) {
	var ts int64
	err := s.DB.QueryRowContext(ctx, `SELECT coalesce(max(ts), 0) FROM events WHERE kind = 'history-sync'`).Scan(&ts)
	return ts, err
}
