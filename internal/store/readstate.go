package store

import (
	"context"
	"database/sql"
	"strings"
)

// Read and reply state, per chat.
//
// The bridge never sends read receipts. It only listens to what the owner's own
// phone tells their linked devices:
//   - receipts of type read, read-self or played whose sender is the owner
//     (their phone reading a message, with or without read receipts switched on);
//   - the markChatAsRead app-state action (a whole chat marked read or unread);
//   - their own outgoing messages, from any of their devices (sending implies they
//     has seen the chat up to then);
//   - the unread counts in the first history sync after linking.

// bumpReadTx moves read_up_to_ts forward (never back).
func (s *Store) bumpReadTx(ctx context.Context, tx *sql.Tx, account, chat string, ts int64, source string, onlyIfUnknown bool) error {
	if ts <= 0 {
		return nil
	}
	if err := ensureChatTx(ctx, tx, account, chat, s.now()); err != nil {
		return err
	}
	q := `UPDATE chats SET read_up_to_ts = ?, read_source = ?, read_updated_at = ?, marked_unread = 0, updated_at = ?
		WHERE account = ? AND chat_jid = ? AND (read_up_to_ts IS NULL OR read_up_to_ts < ?)`
	if onlyIfUnknown {
		q += ` AND read_updated_at IS NULL`
	}
	now := s.now()
	_, err := tx.ExecContext(ctx, q, ts, source, now, now, account, chat, ts)
	return err
}

// MarkReadByIDs applies a read receipt from the owner's own device. ids are the
// messages their phone reported as read; receiptTS is when they read them.
func (s *Store) MarkReadByIDs(ctx context.Context, account, chat string, ids []string, receiptTS int64, source string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	upTo := int64(0)
	if len(ids) > 0 {
		args := []any{account, chat}
		for _, id := range ids {
			args = append(args, id)
		}
		q := `SELECT coalesce(max(ts), 0) FROM messages WHERE account = ? AND chat_jid = ? AND msg_id IN (?` +
			strings.Repeat(",?", len(ids)-1) + `)`
		if err := tx.QueryRowContext(ctx, q, args...).Scan(&upTo); err != nil {
			return err
		}
	}
	if upTo == 0 {
		// The message is not in the log yet (it may still be on its way);
		// everything that arrived before they read it counts as read.
		upTo = receiptTS
	}
	if err := s.bumpReadTx(ctx, tx, account, chat, upTo, source, false); err != nil {
		return err
	}
	return tx.Commit()
}

// ApplyMarkChatAsRead applies the app-state action from the owner's phone.
func (s *Store) ApplyMarkChatAsRead(ctx context.Context, account, chat string, read bool, lastMsgTS, eventTS int64) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if read {
		ts := lastMsgTS
		if ts <= 0 {
			ts = eventTS
		}
		// A chat marked read is read up to its newest message, even if that
		// message is newer than the action's own range.
		var lastIn sql.NullInt64
		_ = tx.QueryRowContext(ctx, `SELECT last_in_ts FROM chats WHERE account = ? AND chat_jid = ?`, account, chat).Scan(&lastIn)
		if lastIn.Valid && lastIn.Int64 > ts && lastIn.Int64 <= eventTS {
			ts = lastIn.Int64
		}
		if err := s.bumpReadTx(ctx, tx, account, chat, ts, "app-state", false); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE chats SET marked_unread = 0 WHERE account = ? AND chat_jid = ?`, account, chat); err != nil {
			return err
		}
	} else {
		if err := ensureChatTx(ctx, tx, account, chat, s.now()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE chats SET marked_unread = 1, read_source = 'app-state', read_updated_at = ?, updated_at = ?
			WHERE account = ? AND chat_jid = ?`, s.now(), s.now(), account, chat); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// HistoryChat is what the phone's history sync says about one chat.
type HistoryChat struct {
	Account      string
	ChatJID      string
	Name         string
	UnreadCount  int64
	MarkedUnread bool
	MutedUntil   int64 // unix seconds, -1 forever, 0 not muted
	Archived     bool
}

// ApplyHistoryChat stores chat-level state from the history sync. Call it
// after the chat's messages have been stored. It only fills read state the
// bridge has not learned live, so it never moves the state backwards.
func (s *Store) ApplyHistoryChat(ctx context.Context, h HistoryChat) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now()
	if err := ensureChatTx(ctx, tx, h.Account, h.ChatJID, now); err != nil {
		return err
	}
	// Groups take their name from the history sync. For a direct chat it
	// counts no more than a push name (and never if it is one of the owner's own
	// names); the saved contact name, when the bridge has one, wins.
	if h.Name != "" {
		if ChatKind(h.ChatJID) == "direct" {
			if err := s.setDirectPushNameTx(ctx, tx, h.Account, h.ChatJID, h.Name); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `UPDATE chats SET name = ? WHERE account = ? AND chat_jid = ?`, h.Name, h.Account, h.ChatJID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chats SET unread_count_hint = ?, archived = ?, muted_until = ?, updated_at = ?
		WHERE account = ? AND chat_jid = ?`, h.UnreadCount, b2i(h.Archived), nullInt(h.MutedUntil), now, h.Account, h.ChatJID); err != nil {
		return err
	}
	// Incoming messages, newest first. The newest UnreadCount of them are
	// unread; the one before them is the last one the owner read.
	var readTS sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT ts FROM messages WHERE account = ? AND chat_jid = ? AND from_me = 0
		AND kind NOT IN ('reaction', 'undecryptable') ORDER BY ts DESC LIMIT 1 OFFSET ?`,
		h.Account, h.ChatJID, h.UnreadCount).Scan(&readTS)
	if err != nil && !isNoRows(err) {
		return err
	}
	if readTS.Valid {
		if err := s.bumpReadTx(ctx, tx, h.Account, h.ChatJID, readTS.Int64, "history", true); err != nil {
			return err
		}
	}
	if h.MarkedUnread {
		if _, err := tx.ExecContext(ctx, `UPDATE chats SET marked_unread = 1
			WHERE account = ? AND chat_jid = ? AND (read_source IS NULL OR read_source = 'history')`,
			h.Account, h.ChatJID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetMute stores a mute change from the owner's phone.
func (s *Store) SetMute(ctx context.Context, account, chat string, mutedUntil int64) error {
	return s.chatUpdate(ctx, account, chat, `muted_until = ?`, nullInt(mutedUntil))
}

// SetArchived stores an archive change from the owner's phone.
func (s *Store) SetArchived(ctx context.Context, account, chat string, archived bool) error {
	return s.chatUpdate(ctx, account, chat, `archived = ?`, b2i(archived))
}

// SetChatName stores a chat's name (group subject or contact name).
func (s *Store) SetChatName(ctx context.Context, account, chat, name string) error {
	if name == "" {
		return nil
	}
	return s.chatUpdate(ctx, account, chat, `name = ?`, name)
}

// SetPriority sets the owner's tag for a chat: vip, client, team, ignore or "".
func (s *Store) SetPriority(ctx context.Context, account, chat, tag string) error {
	return s.chatUpdate(ctx, account, chat, `priority_tag = ?`, nullStr(tag))
}

func (s *Store) chatUpdate(ctx context.Context, account, chat, set string, val any) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := ensureChatTx(ctx, tx, account, chat, s.now()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chats SET `+set+`, updated_at = ? WHERE account = ? AND chat_jid = ?`,
		val, s.now(), account, chat); err != nil {
		return err
	}
	return tx.Commit()
}

// RecomputeChat rebuilds last_in and last_out from the messages table (used
// after an import). Read state is left alone.
func (s *Store) RecomputeChat(ctx context.Context, account, chat string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO chats(account, chat_jid, kind, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(account, chat_jid) DO NOTHING`, account, chat, ChatKind(chat), s.now())
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE chats SET
		last_in_ts = (SELECT max(ts) FROM messages m WHERE m.account = chats.account AND m.chat_jid = chats.chat_jid AND from_me = 0 AND kind NOT IN ('reaction','undecryptable')),
		last_in_msg_id = (SELECT msg_id FROM messages m WHERE m.account = chats.account AND m.chat_jid = chats.chat_jid AND from_me = 0 AND kind NOT IN ('reaction','undecryptable') ORDER BY ts DESC LIMIT 1),
		last_out_ts = (SELECT max(ts) FROM messages m WHERE m.account = chats.account AND m.chat_jid = chats.chat_jid AND from_me = 1 AND kind NOT IN ('reaction','undecryptable')),
		last_out_msg_id = (SELECT msg_id FROM messages m WHERE m.account = chats.account AND m.chat_jid = chats.chat_jid AND from_me = 1 AND kind NOT IN ('reaction','undecryptable') ORDER BY ts DESC LIMIT 1),
		name = CASE WHEN kind = 'direct' THEN name ELSE coalesce(name, (SELECT chat_name FROM messages m WHERE m.account = chats.account AND m.chat_jid = chats.chat_jid AND chat_name IS NOT NULL AND chat_name != '' ORDER BY ts DESC LIMIT 1)) END,
		updated_at = ?
		WHERE account = ? AND chat_jid = ?`, s.now(), account, chat)
	return err
}

// ChatState is the read and reply state of one chat.
type ChatState struct {
	Account      string `json:"account"`
	ChatJID      string `json:"chat"`
	Name         string `json:"name,omitempty"`
	Kind         string `json:"kind"`
	Priority     string `json:"priority,omitempty"`
	Muted        bool   `json:"muted"`
	Archived     bool   `json:"archived"`
	LastInTS     int64  `json:"last_in_ts,omitempty"`
	LastOutTS    int64  `json:"last_out_ts,omitempty"`
	ReadUpToTS   int64  `json:"read_up_to_ts,omitempty"`
	ReadSource   string `json:"read_source,omitempty"`
	MarkedUnread bool   `json:"marked_unread"`
	// Read is true when the owner has read the latest incoming message on their phone.
	// ReadKnown is false when nothing has told the bridge either way yet
	// (for example, chats that exist only in imported history).
	Read      bool `json:"read"`
	ReadKnown bool `json:"read_known"`
	// Waiting counts incoming messages since the owner's last reply in this chat.
	Waiting int64 `json:"waiting"`
	// Preview is the latest incoming message text, only when asked for.
	Preview string `json:"preview,omitempty"`
}

// UnansweredQuery selects chats whose latest incoming message has no reply after it.
type UnansweredQuery struct {
	Accounts      []string // empty means all
	Since         int64    // only chats whose latest incoming message is at or after this time
	IncludeGroups bool
	IncludeMuted  bool
	IncludeIgnore bool
	OnlyUnread    bool // only chats the owner has not read yet
	WithPreview   bool
	Limit         int
}

// Unanswered lists chats with incoming messages not replied to since q.Since,
// newest first. Status updates, broadcasts and channels never appear.
func (s *Store) Unanswered(ctx context.Context, q UnansweredQuery) ([]ChatState, error) {
	where := []string{`c.last_in_ts IS NOT NULL`, `c.last_in_ts > coalesce(c.last_out_ts, 0)`, `c.last_in_ts >= ?`}
	args := []any{q.Since}
	kinds := `'direct'`
	if q.IncludeGroups {
		kinds += `,'group'`
	}
	where = append(where, `c.kind IN (`+kinds+`)`)
	if !q.IncludeIgnore {
		where = append(where, `coalesce(c.priority_tag, '') != 'ignore'`)
	}
	if !q.IncludeMuted {
		where = append(where, `(c.muted_until IS NULL OR (c.muted_until != -1 AND c.muted_until < ?))`)
		args = append(args, s.now())
	}
	if len(q.Accounts) > 0 {
		where = append(where, `c.account IN (?`+strings.Repeat(",?", len(q.Accounts)-1)+`)`)
		for _, a := range q.Accounts {
			args = append(args, a)
		}
	}
	if q.OnlyUnread {
		where = append(where, `(c.marked_unread = 1 OR coalesce(c.read_up_to_ts, 0) < c.last_in_ts)`)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}
	args = append(args, limit)
	return s.chatStates(ctx, strings.Join(where, " AND "), args, q.WithPreview)
}

// Chat returns the state of one chat.
func (s *Store) Chat(ctx context.Context, account, chat string, withPreview bool) (*ChatState, error) {
	out, err := s.chatStates(ctx, `c.account = ? AND c.chat_jid = ?`, []any{account, chat, 1}, withPreview)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return &out[0], nil
}

func (s *Store) chatStates(ctx context.Context, where string, args []any, withPreview bool) ([]ChatState, error) {
	q := `SELECT c.account, c.chat_jid, coalesce(c.name, ''), c.kind, coalesce(c.priority_tag, ''),
		coalesce(c.muted_until, 0), c.archived, coalesce(c.last_in_ts, 0), coalesce(c.last_out_ts, 0),
		coalesce(c.read_up_to_ts, 0), coalesce(c.read_source, ''), c.marked_unread,
		(SELECT count(*) FROM messages m WHERE m.account = c.account AND m.chat_jid = c.chat_jid AND m.from_me = 0
			AND m.kind NOT IN ('reaction','undecryptable') AND m.ts > coalesce(c.last_out_ts, 0)),
		coalesce((SELECT body FROM messages m WHERE m.account = c.account AND m.chat_jid = c.chat_jid AND m.msg_id = c.last_in_msg_id), '')
		FROM chats c WHERE ` + where + ` ORDER BY c.last_in_ts DESC LIMIT ?`
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.now()
	var out []ChatState
	for rows.Next() {
		var c ChatState
		var muted int64
		var archived, marked int
		var preview string
		if err := rows.Scan(&c.Account, &c.ChatJID, &c.Name, &c.Kind, &c.Priority, &muted, &archived,
			&c.LastInTS, &c.LastOutTS, &c.ReadUpToTS, &c.ReadSource, &marked, &c.Waiting, &preview); err != nil {
			return nil, err
		}
		c.Muted = muted == -1 || muted > now
		c.Archived = archived == 1
		c.MarkedUnread = marked == 1
		c.ReadKnown = c.ReadSource != ""
		c.Read = !c.MarkedUnread && c.LastInTS > 0 && c.ReadUpToTS >= c.LastInTS
		if withPreview {
			c.Preview = preview
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
