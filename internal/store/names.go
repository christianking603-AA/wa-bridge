package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// Chat names. A direct chat is named after the other person, never after
// the owner: first the name the owner saved for the contact on their phone, then the
// name the person gave themselves (push name), then their phone number.
// An earlier import recorded the owner's own name as the chat name of many
// direct chats; that column is not trusted for direct chats.

// Name sources, in order of trust.
const (
	NameContact  = "contact"
	NamePushName = "pushname"
	NamePhone    = "phone"
)

func nameRank(source string) int {
	switch source {
	case NameContact:
		return 3
	case NamePushName:
		return 2
	case NamePhone:
		return 1
	}
	return 0
}

const rankSQL = `CASE coalesce(name_source,'') WHEN 'contact' THEN 3 WHEN 'pushname' THEN 2 WHEN 'phone' THEN 1 ELSE 0 END`

// NormName folds case and spacing so names compare the way people read them.
func NormName(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func (s *Store) loadOwnNames(ctx context.Context) {
	var v string
	if err := s.DB.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'own_names'`).Scan(&v); err != nil {
		return
	}
	var list []string
	if json.Unmarshal([]byte(v), &list) == nil {
		s.setOwn(list)
	}
}

func (s *Store) setOwn(list []string) {
	m := map[string]bool{}
	for _, n := range list {
		if k := NormName(n); k != "" {
			m[k] = true
		}
	}
	s.ownMu.Lock()
	s.own = m
	s.ownMu.Unlock()
}

// IsOwnName reports whether a name is one the owner uses themselves (their push names
// and business names on either number).
func (s *Store) IsOwnName(name string) bool {
	s.ownMu.RLock()
	defer s.ownMu.RUnlock()
	return s.own[NormName(name)]
}

// AddOwnNames records names the owner uses themselves, so they are never taken as
// the name of someone else's chat.
func (s *Store) AddOwnNames(ctx context.Context, names ...string) error {
	s.ownMu.RLock()
	var list []string
	for k := range s.own {
		list = append(list, k)
	}
	s.ownMu.RUnlock()
	changed := false
	for _, n := range names {
		if k := NormName(n); k != "" && !s.IsOwnName(k) {
			list = append(list, k)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	b, _ := json.Marshal(list)
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO meta(k, v) VALUES ('own_names', ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, string(b)); err != nil {
		return err
	}
	s.setOwn(list)
	return nil
}

// SetDirectName names a direct chat, unless it already has a name from a
// more trusted source. A newer name from the same source replaces the old.
func (s *Store) SetDirectName(ctx context.Context, account, chat, name, source string) error {
	name = strings.TrimSpace(name)
	if name == "" || ChatKind(chat) != "direct" {
		return nil
	}
	if source == NamePushName && s.IsOwnName(name) {
		return nil
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO chats(account, chat_jid, kind, updated_at) VALUES (?, ?, 'direct', ?)
		ON CONFLICT(account, chat_jid) DO NOTHING`, account, chat, s.now()); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE chats SET name = ?, name_source = ? WHERE account = ? AND chat_jid = ? AND `+rankSQL+` <= ?`,
		name, source, account, chat, nameRank(source))
	return err
}

func (s *Store) setDirectPushNameTx(ctx context.Context, tx *sql.Tx, account, chat, name string) error {
	name = strings.TrimSpace(name)
	if name == "" || s.IsOwnName(name) {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE chats SET name = ?, name_source = 'pushname' WHERE account = ? AND chat_jid = ? AND `+rankSQL+` <= 2`,
		name, account, chat)
	return err
}

// NameLookup answers, for one direct chat, what the bridge's WhatsApp
// session knows: the saved contact name, a push name it has cached, and the
// phone number ("+971...") when the chat id is a LID.
type NameLookup func(ctx context.Context, chat string) (contact, push, phone string)

// BackfillDirectNames renames every direct chat of an account from scratch,
// in the order contact, push name, phone number. lookup may be nil (then
// only push names from the log are used). It returns how many chats changed.
func (s *Store) BackfillDirectNames(ctx context.Context, account string, lookup NameLookup) (int, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT chat_jid, coalesce(name,''), coalesce(name_source,'') FROM chats WHERE account = ? AND kind = 'direct'`, account)
	if err != nil {
		return 0, err
	}
	type cur struct{ jid, name, src string }
	var chats []cur
	for rows.Next() {
		var c cur
		if err := rows.Scan(&c.jid, &c.name, &c.src); err != nil {
			rows.Close()
			return 0, err
		}
		chats = append(chats, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	changed := 0
	for _, c := range chats {
		var contact, cachedPush, phone string
		if lookup != nil {
			contact, cachedPush, phone = lookup(ctx, c.jid)
		}
		name, src := "", ""
		switch {
		case strings.TrimSpace(contact) != "":
			name, src = contact, NameContact
		default:
			if p := s.latestPushName(ctx, account, c.jid); p != "" {
				name, src = p, NamePushName
			} else if cachedPush != "" && !s.IsOwnName(cachedPush) {
				name, src = cachedPush, NamePushName
			} else if phone != "" {
				name, src = phone, NamePhone
			}
		}
		name = strings.TrimSpace(name)
		if name == c.name && src == c.src {
			continue
		}
		var nv, sv any
		if name != "" {
			nv, sv = name, src
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE chats SET name = ?, name_source = ? WHERE account = ? AND chat_jid = ?`,
			nv, sv, account, c.jid); err != nil {
			return changed, err
		}
		changed++
	}
	return changed, nil
}

// latestPushName is the other person's most recent push name in a direct
// chat, ignoring any of the owner's own names.
func (s *Store) latestPushName(ctx context.Context, account, chat string) string {
	rows, err := s.DB.QueryContext(ctx, `SELECT sender_name FROM messages WHERE account = ? AND chat_jid = ? AND from_me = 0
		AND sender_name IS NOT NULL AND trim(sender_name) != '' ORDER BY ts DESC LIMIT 20`, account, chat)
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil && !s.IsOwnName(n) {
			return strings.TrimSpace(n)
		}
	}
	return ""
}

// clearDirectChatNamesOnce removes the chat_name an earlier import stored
// on direct-chat messages (often the owner's own name). It runs once.
func (s *Store) clearDirectChatNamesOnce(ctx context.Context) error {
	var done string
	err := s.DB.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'direct_chat_names_cleared'`).Scan(&done)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE messages SET chat_name = NULL WHERE is_group = 0 AND chat_name IS NOT NULL
		AND chat_jid NOT LIKE '%@g.us'`); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO meta(k, v) VALUES ('direct_chat_names_cleared', strftime('%s','now'))`)
	return err
}
