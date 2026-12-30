package store

import (
	"context"
	"fmt"
)

// SwapStats says what SwapAccounts changed.
type SwapStats struct {
	ImportedRowsRemoved int64
	MessagesSwapped     int64
	ChatsRemoved        int64
	ChatsSwapped        int64
}

// SwapAccounts repairs a swapped pairing: the device linked as "personal"
// was really the owner's work number and the other way round. Everything the
// bridge itself received (live and history sync, read state, media, send
// requests) moves to the other label. Rows that came only from an earlier
// import are removed, because those were imported under the right label.
// Run it only with the bridge stopped.
func (s *Store) SwapAccounts(ctx context.Context) (SwapStats, error) {
	var st SwapStats
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return st, err
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) (int64, error) {
		res, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", q, err)
		}
		return res.RowsAffected()
	}
	if st.ImportedRowsRemoved, err = exec(`DELETE FROM messages WHERE source = 'imported'`); err != nil {
		return st, err
	}
	// The bridge's own rows that an import had also matched: the import
	// will match them again (or not) under the right label.
	if _, err = exec(`UPDATE messages SET imported = 0, import_label = NULL WHERE imported = 1`); err != nil {
		return st, err
	}
	if st.ChatsRemoved, err = exec(`DELETE FROM chats WHERE NOT EXISTS (SELECT 1 FROM messages m WHERE m.account = chats.account AND m.chat_jid = chats.chat_jid)`); err != nil {
		return st, err
	}
	if _, err = exec(`DELETE FROM media_text WHERE NOT EXISTS (SELECT 1 FROM messages m WHERE m.account = media_text.account AND m.chat_jid = media_text.chat_jid AND m.msg_id = media_text.msg_id)`); err != nil {
		return st, err
	}
	if _, err = exec(`DELETE FROM orphan_media`); err != nil {
		return st, err
	}
	for _, tc := range [][2]string{{"accounts", "name"}, {"messages", "account"}, {"chats", "account"},
		{"message_edits", "account"}, {"media_jobs", "account"}, {"outbox", "account"}, {"drafts", "account"}, {"media_text", "account"}} {
		t, col := tc[0], tc[1]
		n, err := exec(`UPDATE ` + t + ` SET ` + col + ` = '_swap' WHERE ` + col + ` = 'personal'`)
		if err != nil {
			return st, err
		}
		if _, err := exec(`UPDATE ` + t + ` SET ` + col + ` = 'personal' WHERE ` + col + ` = 'work'`); err != nil {
			return st, err
		}
		if _, err := exec(`UPDATE ` + t + ` SET ` + col + ` = 'work' WHERE ` + col + ` = '_swap'`); err != nil {
			return st, err
		}
		switch t {
		case "messages":
			st.MessagesSwapped = n
		case "chats":
			st.ChatsSwapped = n
		}
	}
	// Clocks and names may have pointed at removed imported rows.
	if _, err = exec(`UPDATE chats SET
		last_in_ts = (SELECT max(ts) FROM messages m WHERE m.account = chats.account AND m.chat_jid = chats.chat_jid AND from_me = 0 AND kind NOT IN ('reaction','undecryptable')),
		last_in_msg_id = (SELECT msg_id FROM messages m WHERE m.account = chats.account AND m.chat_jid = chats.chat_jid AND from_me = 0 AND kind NOT IN ('reaction','undecryptable') ORDER BY ts DESC LIMIT 1),
		last_out_ts = (SELECT max(ts) FROM messages m WHERE m.account = chats.account AND m.chat_jid = chats.chat_jid AND from_me = 1 AND kind NOT IN ('reaction','undecryptable')),
		last_out_msg_id = (SELECT msg_id FROM messages m WHERE m.account = chats.account AND m.chat_jid = chats.chat_jid AND from_me = 1 AND kind NOT IN ('reaction','undecryptable') ORDER BY ts DESC LIMIT 1),
		name = CASE WHEN kind = 'direct' THEN NULL ELSE name END,
		name_source = NULL,
		updated_at = ?`, s.now()); err != nil {
		return st, err
	}
	if _, err = exec(`INSERT INTO events(account, ts, kind, detail) VALUES (NULL, ?, 'accounts-swapped', ?)`, s.now(),
		fmt.Sprintf("imported_removed=%d messages=%d chats=%d", st.ImportedRowsRemoved, st.MessagesSwapped, st.ChatsSwapped)); err != nil {
		return st, err
	}
	if err := tx.Commit(); err != nil {
		return st, err
	}
	for _, a := range []string{"personal", "work"} {
		if _, err := s.BackfillDirectNames(ctx, a, nil); err != nil {
			return st, err
		}
	}
	return st, nil
}
