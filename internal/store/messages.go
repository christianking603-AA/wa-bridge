package store

import (
	"context"
	"database/sql"
)

// Message is one logged WhatsApp message.
type Message struct {
	Account     string
	ChatJID     string
	MsgID       string
	ChatName    string
	SenderJID   string
	SenderName  string
	IsGroup     bool
	FromMe      bool
	TS          int64
	Kind        string
	Body        string
	ReplyToID   string
	QuotedText  string
	Mime        string
	FileName    string
	MediaPath   string
	MediaSize   int64
	MediaSHA256 string
	MediaStatus string
	Source      string // live, history, imported
	ImportLabel string
}

// Conversational reports whether a message of this kind can need an answer
// (or is an answer). Reactions, and placeholders for messages that could not
// be decrypted, are logged but do not move the reply clock.
func Conversational(kind string) bool {
	switch kind {
	case "reaction", "undecryptable", "":
		return false
	}
	return true
}

// UpsertResult says what an upsert did.
type UpsertResult int

const (
	Inserted UpsertResult = iota
	Merged
	Unchanged
)

// UpsertMessage stores m. A message already present is kept; the second copy
// only fills gaps (and an import marks the row as imported). It then updates
// the chat's read and reply state.
func (s *Store) UpsertMessage(ctx context.Context, m *Message) (UpsertResult, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Unchanged, err
	}
	defer tx.Rollback()
	res, err := s.upsertMessageTx(ctx, tx, m)
	if err != nil {
		return Unchanged, err
	}
	if err := s.touchChatTx(ctx, tx, m); err != nil {
		return Unchanged, err
	}
	return res, tx.Commit()
}

func (s *Store) upsertMessageTx(ctx context.Context, tx *sql.Tx, m *Message) (UpsertResult, error) {
	var exSource, exKind string
	var exImported int
	var exMediaStatus sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT source, kind, imported, media_status FROM messages
		WHERE account = ? AND chat_jid = ? AND msg_id = ?`, m.Account, m.ChatJID, m.MsgID).
		Scan(&exSource, &exKind, &exImported, &exMediaStatus)
	imported := 0
	if m.Source == "imported" {
		imported = 1
	}
	if isNoRows(err) {
		_, err = tx.ExecContext(ctx, `INSERT INTO messages (
			account, chat_jid, msg_id, chat_name, sender_jid, sender_name, is_group, from_me, ts, kind,
			body, reply_to_id, quoted_text, mime, file_name, media_path, media_size, media_sha256, media_status,
			source, imported, import_label, ingested_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			m.Account, m.ChatJID, m.MsgID, nullStr(m.ChatName), nullStr(m.SenderJID), nullStr(m.SenderName),
			b2i(m.IsGroup), b2i(m.FromMe), m.TS, m.Kind,
			nullStr(m.Body), nullStr(m.ReplyToID), nullStr(m.QuotedText), nullStr(m.Mime), nullStr(m.FileName),
			nullStr(m.MediaPath), nullInt(m.MediaSize), nullStr(m.MediaSHA256), nullStr(m.MediaStatus),
			m.Source, imported, nullStr(m.ImportLabel), s.now())
		if err != nil {
			return Unchanged, err
		}
		return Inserted, nil
	} else if err != nil {
		return Unchanged, err
	}

	switch {
	case m.Source == "imported":
		// Keep what the bridge saw itself; mark the row as also imported and
		// take the observer's media file if the bridge has none.
		_, err = tx.ExecContext(ctx, `UPDATE messages SET imported = 1,
			import_label = coalesce(import_label, ?),
			chat_name = coalesce(chat_name, ?), sender_name = coalesce(sender_name, ?),
			quoted_text = coalesce(quoted_text, ?),
			media_path = CASE WHEN (media_path IS NULL OR media_status NOT LIKE 'saved%') AND ? IS NOT NULL THEN ? ELSE media_path END,
			media_size = CASE WHEN (media_path IS NULL OR media_status NOT LIKE 'saved%') AND ? IS NOT NULL THEN ? ELSE media_size END,
			media_sha256 = CASE WHEN (media_path IS NULL OR media_status NOT LIKE 'saved%') AND ? IS NOT NULL THEN ? ELSE media_sha256 END,
			media_status = CASE WHEN (media_path IS NULL OR media_status NOT LIKE 'saved%') AND ? IS NOT NULL THEN ? ELSE media_status END
			WHERE account = ? AND chat_jid = ? AND msg_id = ?`,
			nullStr(m.ImportLabel), nullStr(m.ChatName), nullStr(m.SenderName), nullStr(m.QuotedText),
			nullStr(m.MediaPath), nullStr(m.MediaPath),
			nullStr(m.MediaPath), nullInt(m.MediaSize),
			nullStr(m.MediaPath), nullStr(m.MediaSHA256),
			nullStr(m.MediaPath), nullStr(m.MediaStatus),
			m.Account, m.ChatJID, m.MsgID)
		if err != nil {
			return Unchanged, err
		}
		if exImported == 1 {
			return Unchanged, nil
		}
		return Merged, nil
	case exSource == "imported" || exKind == "undecryptable":
		// The bridge's own copy is richer than an imported row or a
		// placeholder: take its structured fields, keep the imported flag.
		_, err = tx.ExecContext(ctx, `UPDATE messages SET source = ?, kind = ?,
			body = coalesce(?, body), reply_to_id = coalesce(?, reply_to_id),
			sender_jid = coalesce(?, sender_jid), sender_name = coalesce(?, sender_name),
			chat_name = coalesce(?, chat_name), mime = coalesce(?, mime), file_name = coalesce(?, file_name),
			ts = ?
			WHERE account = ? AND chat_jid = ? AND msg_id = ?`,
			m.Source, m.Kind, nullStr(m.Body), nullStr(m.ReplyToID), nullStr(m.SenderJID), nullStr(m.SenderName),
			nullStr(m.ChatName), nullStr(m.Mime), nullStr(m.FileName), m.TS,
			m.Account, m.ChatJID, m.MsgID)
		if err != nil {
			return Unchanged, err
		}
		return Merged, nil
	default:
		// Live and history copies of the same message: fill gaps only.
		_, err = tx.ExecContext(ctx, `UPDATE messages SET chat_name = coalesce(chat_name, ?),
			sender_name = coalesce(sender_name, ?) WHERE account = ? AND chat_jid = ? AND msg_id = ?`,
			nullStr(m.ChatName), nullStr(m.SenderName), m.Account, m.ChatJID, m.MsgID)
		return Unchanged, err
	}
}

// touchChatTx makes sure the chat row exists and moves its clocks forward.
func (s *Store) touchChatTx(ctx context.Context, tx *sql.Tx, m *Message) error {
	if err := ensureChatTx(ctx, tx, m.Account, m.ChatJID, s.now()); err != nil {
		return err
	}
	if ChatKind(m.ChatJID) == "direct" {
		// A direct chat is named after the other person: their push name
		// unless the bridge already has the name the owner saved for them. The
		// message's chat_name is not used (the observer stored the owner's own
		// name there).
		if !m.FromMe {
			if err := s.setDirectPushNameTx(ctx, tx, m.Account, m.ChatJID, m.SenderName); err != nil {
				return err
			}
		}
	} else if m.ChatName != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE chats SET name = coalesce(name, ?) WHERE account = ? AND chat_jid = ?`,
			m.ChatName, m.Account, m.ChatJID); err != nil {
			return err
		}
	}
	if m.FromMe {
		// Anything the owner sends or reacts with shows they have seen the chat up to then.
		if err := s.bumpReadTx(ctx, tx, m.Account, m.ChatJID, m.TS, "own-reply", false); err != nil {
			return err
		}
	}
	if !Conversational(m.Kind) {
		return nil
	}
	now := s.now()
	if m.FromMe {
		_, err := tx.ExecContext(ctx, `UPDATE chats SET last_out_ts = ?, last_out_msg_id = ?, updated_at = ?
			WHERE account = ? AND chat_jid = ? AND (last_out_ts IS NULL OR last_out_ts <= ?)`,
			m.TS, m.MsgID, now, m.Account, m.ChatJID, m.TS)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE chats SET last_in_ts = ?, last_in_msg_id = ?, updated_at = ?
		WHERE account = ? AND chat_jid = ? AND (last_in_ts IS NULL OR last_in_ts <= ?)`,
		m.TS, m.MsgID, now, m.Account, m.ChatJID, m.TS)
	return err
}

func ensureChatTx(ctx context.Context, tx *sql.Tx, account, chat string, now int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO chats(account, chat_jid, kind, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(account, chat_jid) DO NOTHING`, account, chat, ChatKind(chat), now)
	return err
}

// ApplyEdit records an edit of an earlier message, keeping the old text.
func (s *Store) ApplyEdit(ctx context.Context, account, chat, msgID string, editTS int64, newBody string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT body FROM messages WHERE account = ? AND chat_jid = ? AND msg_id = ?`,
		account, chat, msgID).Scan(&old)
	if err != nil && !isNoRows(err) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO message_edits(account, chat_jid, msg_id, edit_ts, old_body, new_body)
		VALUES (?, ?, ?, ?, ?, ?)`, account, chat, msgID, editTS, old, nullStr(newBody)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET body = ?, edited_at = ? WHERE account = ? AND chat_jid = ? AND msg_id = ?`,
		nullStr(newBody), editTS, account, chat, msgID); err != nil {
		return err
	}
	return tx.Commit()
}

// ApplyRevoke marks a message as deleted for everyone. The text is kept, so
// nothing already logged is lost.
func (s *Store) ApplyRevoke(ctx context.Context, account, chat, msgID string, ts int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE messages SET revoked_at = ? WHERE account = ? AND chat_jid = ? AND msg_id = ?`,
		ts, account, chat, msgID)
	return err
}

// MarkDeletedForMe records that the owner deleted a message on one of their devices.
func (s *Store) MarkDeletedForMe(ctx context.Context, account, chat, msgID string, ts int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE messages SET deleted_for_me_at = ? WHERE account = ? AND chat_jid = ? AND msg_id = ?`,
		ts, account, chat, msgID)
	return err
}

// SetMediaResult stores the outcome of a media download.
func (s *Store) SetMediaResult(ctx context.Context, account, chat, msgID, path string, size int64, sha, status string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE messages SET media_path = coalesce(?, media_path), media_size = coalesce(?, media_size),
		media_sha256 = coalesce(?, media_sha256), media_status = ? WHERE account = ? AND chat_jid = ? AND msg_id = ?`,
		nullStr(path), nullInt(size), nullStr(sha), status, account, chat, msgID)
	return err
}

// MediaJob is a pending media download.
type MediaJob struct {
	Account  string
	ChatJID  string
	MsgID    string
	Kind     string
	Proto    []byte
	Attempts int
}

// QueueMedia stores a media download for the worker. A job already queued is kept.
func (s *Store) QueueMedia(ctx context.Context, j MediaJob) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO media_jobs(account, chat_jid, msg_id, kind, proto, next_try)
		VALUES (?, ?, ?, ?, ?, 0) ON CONFLICT(account, chat_jid, msg_id) DO NOTHING`,
		j.Account, j.ChatJID, j.MsgID, j.Kind, j.Proto)
	return err
}

// NextMediaJobs returns jobs that are due, oldest first.
func (s *Store) NextMediaJobs(ctx context.Context, account string, limit int) ([]MediaJob, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT account, chat_jid, msg_id, kind, proto, attempts FROM media_jobs
		WHERE account = ? AND next_try <= ? ORDER BY next_try, rowid LIMIT ?`, account, s.now(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MediaJob
	for rows.Next() {
		var j MediaJob
		if err := rows.Scan(&j.Account, &j.ChatJID, &j.MsgID, &j.Kind, &j.Proto, &j.Attempts); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// FinishMediaJob removes a job (done, or given up).
func (s *Store) FinishMediaJob(ctx context.Context, j MediaJob) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM media_jobs WHERE account = ? AND chat_jid = ? AND msg_id = ?`,
		j.Account, j.ChatJID, j.MsgID)
	return err
}

// RetryMediaJob schedules another attempt.
func (s *Store) RetryMediaJob(ctx context.Context, j MediaJob, errText string, delaySec int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE media_jobs SET attempts = attempts + 1, last_error = ?, next_try = ?
		WHERE account = ? AND chat_jid = ? AND msg_id = ?`, errText, s.now()+delaySec, j.Account, j.ChatJID, j.MsgID)
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// MediaInfo is what the media worker needs to name a file.
type MediaInfo struct {
	TS       int64
	Mime     string
	FileName string
}

// MediaInfo looks up a message's time, mime type and file name.
func (s *Store) MediaInfo(ctx context.Context, account, chat, msgID string) (MediaInfo, error) {
	var mi MediaInfo
	err := s.DB.QueryRowContext(ctx, `SELECT ts, coalesce(mime, ''), coalesce(file_name, '') FROM messages
		WHERE account = ? AND chat_jid = ? AND msg_id = ?`, account, chat, msgID).Scan(&mi.TS, &mi.Mime, &mi.FileName)
	return mi, err
}
