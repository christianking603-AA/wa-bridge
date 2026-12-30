package store

import (
	"context"
	"database/sql"
	"errors"
)

// Older history (backfill). The bridge asks the owner's own phone for the
// messages before the oldest one it has, chat by chat, while the owner has
// switched backfill on. Nothing here sends; it only decides what to ask
// for next and records progress.

// BackfillEnabled reports the backfill switch (off until the owner turns it on).
func (s *Store) BackfillEnabled(ctx context.Context) (bool, error) {
	var v string
	err := s.DB.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'backfill'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return v == "on", err
}

// SetBackfill flips the backfill switch.
func (s *Store) SetBackfill(ctx context.Context, on bool) error {
	v := "off"
	if on {
		v = "on"
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO meta(k, v) VALUES ('backfill', ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, v)
	return err
}

// BackfillTarget is the next chat to ask about, and its oldest message as
// WhatsApp knows it.
type BackfillTarget struct {
	ChatJID    string
	OldestID   string
	OldestTS   int64
	OldestMine bool
	AskedTS    int64 // oldest message named by the previous request (0 if none)
	AskedAt    int64
}

// realSources are messages WhatsApp itself delivered: only those can anchor a
// request (imported or exported rows carry ids the phone does not know).
const realSources = `('live','history')`

// NextBackfill picks the chat to ask about next: not finished, not asked in
// the last retryAfter seconds, most recently active first. ok is false when
// nothing is due.
func (s *Store) NextBackfill(ctx context.Context, account string, now, retryAfter int64) (BackfillTarget, bool, error) {
	for tries := 0; tries < 50; tries++ {
		var t BackfillTarget
		var asked, at sql.NullInt64
		err := s.DB.QueryRowContext(ctx, `SELECT c.chat_jid, b.asked_oldest_ts, b.asked_at FROM chats c
			LEFT JOIN backfill b ON b.account = c.account AND b.chat_jid = c.chat_jid
			WHERE c.account = ? AND c.kind IN ('direct','group') AND coalesce(b.done,0) = 0
			  AND (b.asked_at IS NULL OR b.asked_at < ?)
			ORDER BY max(coalesce(c.last_in_ts,0), coalesce(c.last_out_ts,0)) DESC, c.chat_jid LIMIT 1`,
			account, now-retryAfter).Scan(&t.ChatJID, &asked, &at)
		if errors.Is(err, sql.ErrNoRows) {
			return BackfillTarget{}, false, nil
		}
		if err != nil {
			return BackfillTarget{}, false, err
		}
		t.AskedTS, t.AskedAt = asked.Int64, at.Int64
		var mine int
		err = s.DB.QueryRowContext(ctx, `SELECT msg_id, ts, from_me FROM messages
			WHERE account = ? AND chat_jid = ? AND source IN `+realSources+` ORDER BY ts, msg_id LIMIT 1`,
			account, t.ChatJID).Scan(&t.OldestID, &t.OldestTS, &mine)
		if errors.Is(err, sql.ErrNoRows) {
			// Nothing to anchor a request on: nothing to ask.
			if err := s.FinishBackfill(ctx, account, t.ChatJID); err != nil {
				return BackfillTarget{}, false, err
			}
			continue
		}
		if err != nil {
			return BackfillTarget{}, false, err
		}
		t.OldestMine = mine == 1
		return t, true, nil
	}
	return BackfillTarget{}, false, nil
}

// RecordBackfillAsk notes a request. noProgress says the phone answered the
// previous request without anything older; after maxNoProgress of those in
// a row the chat is finished.
func (s *Store) RecordBackfillAsk(ctx context.Context, account, chat string, oldestTS, now int64, noProgress bool, maxNoProgress int) (bool, error) {
	np := 0
	if noProgress {
		np = 1
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO backfill(account, chat_jid, asked_oldest_ts, asked_at, rounds, no_progress)
		VALUES (?, ?, ?, ?, 1, 0)
		ON CONFLICT(account, chat_jid) DO UPDATE SET asked_oldest_ts = excluded.asked_oldest_ts, asked_at = excluded.asked_at,
			rounds = rounds + 1, no_progress = CASE WHEN ? = 1 THEN no_progress + 1 ELSE 0 END`,
		account, chat, oldestTS, now, np)
	if err != nil {
		return false, err
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT no_progress FROM backfill WHERE account = ? AND chat_jid = ?`, account, chat).Scan(&n); err != nil {
		return false, err
	}
	if n >= maxNoProgress {
		return true, s.FinishBackfill(ctx, account, chat)
	}
	return false, nil
}

// FinishBackfill marks a chat as having nothing older on the phone.
func (s *Store) FinishBackfill(ctx context.Context, account, chat string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO backfill(account, chat_jid, done) VALUES (?, ?, 1)
		ON CONFLICT(account, chat_jid) DO UPDATE SET done = 1`, account, chat)
	return err
}

// ResetBackfill starts every chat of an account (or all accounts) again.
func (s *Store) ResetBackfill(ctx context.Context, account string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM backfill WHERE ? = '' OR account = ?`, account, account)
	return err
}

// BackfillProgress counts chats per state for one account.
type BackfillProgress struct {
	Account  string `json:"account"`
	Chats    int    `json:"chats"`
	Done     int    `json:"done"`
	Started  int    `json:"started"`
	Rounds   int    `json:"rounds"`
	OldestTS int64  `json:"oldest_ts"` // oldest message WhatsApp delivered, any chat
}

// BackfillStatus reports progress for an account.
func (s *Store) BackfillStatus(ctx context.Context, account string) (BackfillProgress, error) {
	p := BackfillProgress{Account: account}
	err := s.DB.QueryRowContext(ctx, `SELECT count(*),
		coalesce(sum(coalesce(b.done,0)),0),
		coalesce(sum(CASE WHEN b.rounds > 0 AND coalesce(b.done,0) = 0 THEN 1 ELSE 0 END),0),
		coalesce(sum(coalesce(b.rounds,0)),0)
		FROM chats c LEFT JOIN backfill b ON b.account = c.account AND b.chat_jid = c.chat_jid
		WHERE c.account = ? AND c.kind IN ('direct','group')`, account).Scan(&p.Chats, &p.Done, &p.Started, &p.Rounds)
	if err != nil {
		return p, err
	}
	var oldest sql.NullInt64
	err = s.DB.QueryRowContext(ctx, `SELECT min(ts) FROM messages WHERE account = ? AND source IN `+realSources, account).Scan(&oldest)
	p.OldestTS = oldest.Int64
	return p, err
}

// OldestRealMessage is the time of the oldest message WhatsApp delivered for
// a chat (0 if none). An export import adds only messages before it.
func (s *Store) OldestRealMessage(ctx context.Context, account, chat string) (int64, error) {
	var ts sql.NullInt64
	err := s.DB.QueryRowContext(ctx, `SELECT min(ts) FROM messages WHERE account = ? AND chat_jid = ? AND source IN `+realSources,
		account, chat).Scan(&ts)
	return ts.Int64, err
}
