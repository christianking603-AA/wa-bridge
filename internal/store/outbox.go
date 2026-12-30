package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Version 2: what the sender needs from the log. Nothing here sends; it
// records send requests and answers the sender's checks.

// SendingEnabled reports the sending switch. It is off until the owner turns it on.
func (s *Store) SendingEnabled(ctx context.Context) (bool, error) {
	var v string
	err := s.DB.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'sending'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return v == "on", err
}

// SetSending flips the sending switch.
func (s *Store) SetSending(ctx context.Context, on bool) error {
	v := "off"
	if on {
		v = "on"
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO meta(k, v) VALUES ('sending', ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, v)
	return err
}

// NewChatsEnabled reports the second switch, for starting chats with new
// numbers and creating groups. It is off until the owner turns it on, and
// only matters while the sending switch is on too.
func (s *Store) NewChatsEnabled(ctx context.Context) (bool, error) {
	var v string
	err := s.DB.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'new_chats'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return v == "on", err
}

// SetNewChats flips the new chats and groups switch.
func (s *Store) SetNewChats(ctx context.Context, on bool) error {
	v := "off"
	if on {
		v = "on"
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO meta(k, v) VALUES ('new_chats', ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, v)
	return err
}

// Outbox ops besides an ordinary message (op empty).
const (
	OpLookup   = "lookup"    // a check whether a number is on WhatsApp (nothing sent)
	OpNewChat  = "new_chat"  // a first message to a number the log has never seen
	OpNewGroup = "new_group" // a group created from the bridge
)

// OutboxEntry is one send request. It never holds the message text.
type OutboxEntry struct {
	ID          int64  `json:"id"`
	Account     string `json:"account"`
	ChatJID     string `json:"chat"`
	TextSHA256  string `json:"-"`
	TextLen     int    `json:"text_len"`
	ReplyTo     string `json:"reply_to,omitempty"`
	MsgID       string `json:"msg_id,omitempty"`
	Status      string `json:"status"`
	Detail      string `json:"detail,omitempty"`
	RequestedAt int64  `json:"requested_at"`
	SentAt      int64  `json:"sent_at,omitempty"`
	FileKind    string `json:"file_kind,omitempty"` // image, video, audio, voice, document; empty for text
	FileSHA256  string `json:"-"`
	FileSize    int64  `json:"file_size,omitempty"`
	Op          string `json:"op,omitempty"` // empty for a message in a known chat; see the Op constants
}

// AddOutbox records a request and returns its id.
func (s *Store) AddOutbox(ctx context.Context, e OutboxEntry) (int64, error) {
	if e.RequestedAt == 0 {
		e.RequestedAt = s.now()
	}
	res, err := s.DB.ExecContext(ctx, `INSERT INTO outbox(account, chat_jid, text_sha256, text_len, reply_to, msg_id, status, detail, requested_at,
		file_kind, file_sha256, file_size, op)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.Account, e.ChatJID, e.TextSHA256, e.TextLen, nullStr(e.ReplyTo), nullStr(e.MsgID), e.Status, nullStr(e.Detail), e.RequestedAt,
		nullStr(e.FileKind), nullStr(e.FileSHA256), nullInt(e.FileSize), nullStr(e.Op))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishOutbox sets the outcome of a request.
func (s *Store) FinishOutbox(ctx context.Context, id int64, status, detail string, sentAt int64) error {
	var sent any
	if sentAt > 0 {
		sent = sentAt
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE outbox SET status = ?, detail = ?, sent_at = ? WHERE id = ?`, status, nullStr(detail), sent, id)
	return err
}

// SetOutboxChat records the chat a request ended up in (a new group's id).
func (s *Store) SetOutboxChat(ctx context.Context, id int64, chat string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE outbox SET chat_jid = ? WHERE id = ?`, chat, id)
	return err
}

// CountOps counts requests of one op for an account since a time: lookups
// made, or new chats and groups that went out (or may have).
func (s *Store) CountOps(ctx context.Context, account, op string, since int64) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE account = ? AND op = ? AND requested_at >= ?
		AND status IN ('looked_up','sending','sent','failed')`, account, op, since).Scan(&n)
	return n, err
}

// SameOpSince reports whether the same request of one op (by hash) went
// out since a time, whatever chat it ended up in.
func (s *Store) SameOpSince(ctx context.Context, account, op, sha string, since int64) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE account = ? AND op = ? AND text_sha256 = ?
		AND requested_at >= ? AND status IN ('sending','sent')`, account, op, sha, since).Scan(&n)
	return n > 0, err
}

// CountSends counts requests that went out, are going out, or failed in a
// way that may still have delivered, for an account since a time. Refused
// requests do not count.
func (s *Store) CountSends(ctx context.Context, account string, since int64) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE account = ? AND requested_at >= ? AND status IN ('sending','sent','failed')`,
		account, since).Scan(&n)
	return n, err
}

// SameTextSince reports whether the same text already went to the same chat
// since a time.
func (s *Store) SameTextSince(ctx context.Context, account, chat, textSHA string, since int64) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE account = ? AND chat_jid = ? AND text_sha256 = ?
		AND requested_at >= ? AND status IN ('sending','sent')`, account, chat, textSHA, since).Scan(&n)
	return n > 0, err
}

// RecentOutbox lists the latest requests, newest first.
func (s *Store) RecentOutbox(ctx context.Context, limit int) ([]OutboxEntry, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, account, chat_jid, text_len, coalesce(reply_to,''), coalesce(msg_id,''), status,
		coalesce(detail,''), requested_at, coalesce(sent_at,0),
		coalesce(file_kind,''), coalesce(file_size,0), coalesce(op,'') FROM outbox ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxEntry
	for rows.Next() {
		var e OutboxEntry
		if err := rows.Scan(&e.ID, &e.Account, &e.ChatJID, &e.TextLen, &e.ReplyTo, &e.MsgID, &e.Status, &e.Detail, &e.RequestedAt, &e.SentAt, &e.FileKind, &e.FileSize, &e.Op); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SendTarget is what the log knows about a chat the owner wants to write to.
type SendTarget struct {
	Kind     string   // direct, group, status, broadcast, newsletter
	Messages int      // messages logged in the chat
	Names    []string // every name the chat is known by: its own name and the names its members use
}

// SendTarget looks a chat up. It returns nil when the log has no message in
// it (and it is not a group the bridge created).
func (s *Store) SendTarget(ctx context.Context, account, chat string) (*SendTarget, error) {
	t := &SendTarget{Kind: ChatKind(chat)}
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE account = ? AND chat_jid = ?`, account, chat).Scan(&t.Messages); err != nil {
		return nil, err
	}
	if t.Messages == 0 {
		// A group the bridge created for the owner is known from the start,
		// before anyone has written in it.
		var made int
		if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE account = ? AND chat_jid = ? AND op = ? AND status = 'sent'`,
			account, chat, OpNewGroup).Scan(&made); err != nil {
			return nil, err
		}
		if made == 0 {
			return nil, nil
		}
	}
	seen := map[string]bool{}
	add := func(n string) {
		n = strings.TrimSpace(n)
		if n != "" && !seen[n] {
			seen[n] = true
			t.Names = append(t.Names, n)
		}
	}
	var name sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT name FROM chats WHERE account = ? AND chat_jid = ?`, account, chat).Scan(&name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// The name the read tools show comes first, and is what Claude should pass.
	add(name.String)
	var q string
	if t.Kind == "direct" {
		// Also the names the other person has used for themselves. Never a
		// message's chat_name (the observer stored the owner's own name there),
		// never the owner's own messages, never one of the owner's own names.
		q = `SELECT DISTINCT sender_name FROM messages WHERE account = ? AND chat_jid = ? AND from_me = 0
			AND sender_name IS NOT NULL AND trim(sender_name) != ''`
	} else {
		q = `SELECT DISTINCT chat_name FROM messages WHERE account = ? AND chat_jid = ? AND chat_name IS NOT NULL AND trim(chat_name) != ''`
	}
	rows, err := s.DB.QueryContext(ctx, q+` LIMIT 50`, account, chat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if t.Kind == "direct" && s.IsOwnName(n) {
			continue
		}
		add(n)
	}
	return t, rows.Err()
}

// QuotedMessage is the part of a logged message needed to quote it in a reply.
type QuotedMessage struct {
	FromMe    bool
	SenderJID string
	Kind      string
	Body      string
}

// Quoted returns a logged message to reply to, or nil if it is not in that chat.
func (s *Store) Quoted(ctx context.Context, account, chat, msgID string) (*QuotedMessage, error) {
	var q QuotedMessage
	err := s.DB.QueryRowContext(ctx, `SELECT from_me, coalesce(sender_jid,''), coalesce(kind,''), coalesce(body,'')
		FROM messages WHERE account = ? AND chat_jid = ? AND msg_id = ?`, account, chat, msgID).Scan(&q.FromMe, &q.SenderJID, &q.Kind, &q.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &q, nil
}
