// Package store is the bridge's own log: messages, chats, read and reply
// state, events and imported history. It never holds WhatsApp session keys;
// those live in a separate session database owned by whatsmeow.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// Store wraps the bridge database.
type Store struct {
	DB     *sql.DB
	HasFTS bool
	// HasMedia: the media_text table exists (schema 4); HasMediaFTS: its
	// full-text index too.
	HasMedia    bool
	HasMediaFTS bool
	nowFunc     func() time.Time

	ownMu sync.RWMutex
	own   map[string]bool // The owner's own names, folded (see names.go)
}

// Open opens (and creates or upgrades) the bridge database at path.
func Open(ctx context.Context, path string) (*Store, error) {
	// _txlock=immediate: every transaction takes the write lock when it
	// starts and waits its turn (busy_timeout). A deferred transaction that
	// reads first and writes later fails at once with "database is locked"
	// when another process (the importer, the bridge) wrote in between.
	dsn := fmt.Sprintf("file:%s?_foreign_keys=on&_busy_timeout=30000&_journal_mode=WAL&_synchronous=NORMAL&_txlock=immediate", path)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	// One writer keeps SQLite simple and avoids "database is locked".
	db.SetMaxOpenConns(1)
	s := &Store{DB: db, nowFunc: time.Now}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// OpenReadOnly opens the bridge database for reading only (the connector
// uses this). It never creates or changes the schema.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	dsn := fmt.Sprintf("file:%s?mode=ro&_busy_timeout=10000&_query_only=true", path)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	s := &Store{DB: db, nowFunc: time.Now}
	s.loadOwnNames(ctx)
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name = 'messages_fts'`).Scan(&n); err != nil {
		db.Close()
		return nil, err
	}
	s.HasFTS = n == 1
	// The media tables arrive with schema version 4; an older log still
	// answers everything else.
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name IN ('media_text', 'media_fts')`).Scan(&n); err != nil {
		db.Close()
		return nil, err
	}
	s.HasMedia, s.HasMediaFTS = n >= 1, n == 2
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) now() int64 { return s.nowFunc().Unix() }

// SetClock replaces the clock (tests only).
func (s *Store) SetClock(f func() time.Time) { s.nowFunc = f }

const schemaVersion = 6

var schema = []string{
	`CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT)`,
	`CREATE TABLE IF NOT EXISTS accounts (
		name          TEXT PRIMARY KEY,         -- 'personal' or 'work'
		jid           TEXT,                     -- linked device JID
		linked_at     INTEGER,
		unlinked_at   INTEGER,
		business_name TEXT,
		platform      TEXT
	)`,
	`CREATE TABLE IF NOT EXISTS messages (
		account        TEXT NOT NULL,
		chat_jid       TEXT NOT NULL,
		msg_id         TEXT NOT NULL,
		chat_name      TEXT,
		sender_jid     TEXT,
		sender_name    TEXT,
		is_group       INTEGER NOT NULL DEFAULT 0,
		from_me        INTEGER NOT NULL DEFAULT 0,
		ts             INTEGER NOT NULL,           -- unix seconds, message time
		kind           TEXT NOT NULL,              -- text, image, video, gif, audio, voice, document, sticker, location, contact, poll, reaction, undecryptable, other
		body           TEXT,
		reply_to_id    TEXT,
		quoted_text    TEXT,
		mime           TEXT,
		file_name      TEXT,
		media_path     TEXT,
		media_size     INTEGER,
		media_sha256   TEXT,
		media_status   TEXT,                       -- pending, saved, skipped: ..., failed: ..., imported: ...
		source         TEXT NOT NULL,              -- live, history, imported
		imported       INTEGER NOT NULL DEFAULT 0, -- 1 when this row also came from an earlier import
		import_label   TEXT,
		edited_at      INTEGER,
		revoked_at     INTEGER,
		deleted_for_me_at INTEGER,
		ingested_at    INTEGER NOT NULL,
		PRIMARY KEY (account, chat_jid, msg_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_messages_chat_ts ON messages(account, chat_jid, ts)`,
	`CREATE INDEX IF NOT EXISTS idx_messages_ts ON messages(account, ts)`,
	`CREATE TABLE IF NOT EXISTS message_edits (
		account   TEXT NOT NULL,
		chat_jid  TEXT NOT NULL,
		msg_id    TEXT NOT NULL,
		edit_ts   INTEGER NOT NULL,
		old_body  TEXT,
		new_body  TEXT,
		PRIMARY KEY (account, chat_jid, msg_id, edit_ts)
	)`,
	`CREATE TABLE IF NOT EXISTS chats (
		account           TEXT NOT NULL,
		chat_jid          TEXT NOT NULL,
		name              TEXT,
		kind              TEXT NOT NULL DEFAULT 'direct', -- direct, group, broadcast, status, newsletter
		muted_until       INTEGER,        -- unix seconds; -1 means muted forever
		archived          INTEGER NOT NULL DEFAULT 0,
		priority_tag      TEXT,           -- vip, client, team, ignore (set by the owner later)
		last_in_ts        INTEGER,        -- latest incoming message that can need an answer
		last_in_msg_id    TEXT,
		last_out_ts       INTEGER,        -- latest message the owner sent, from any of their devices
		last_out_msg_id   TEXT,
		read_up_to_ts     INTEGER,        -- the owner has read incoming messages up to this time
		read_source       TEXT,           -- receipt, read-self, played, app-state, own-reply, history
		read_updated_at   INTEGER,
		marked_unread     INTEGER NOT NULL DEFAULT 0,
		unread_count_hint INTEGER,        -- from the phone's history sync
		updated_at        INTEGER NOT NULL,
		PRIMARY KEY (account, chat_jid)
	)`,
	`CREATE TABLE IF NOT EXISTS drafts (
		-- Reserved for a later version. Version 1 has no code that writes or sends drafts.
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		account     TEXT NOT NULL,
		chat_jid    TEXT NOT NULL,
		text        TEXT NOT NULL,
		drafted_by  TEXT,
		status      TEXT NOT NULL DEFAULT 'waiting',
		created_at  INTEGER NOT NULL,
		approved_at INTEGER,
		sent_at     INTEGER
	)`,
	`CREATE TABLE IF NOT EXISTS events (
		id      INTEGER PRIMARY KEY AUTOINCREMENT,
		account TEXT,
		ts      INTEGER NOT NULL,
		kind    TEXT NOT NULL,
		detail  TEXT                 -- never message content
	)`,
	`CREATE INDEX IF NOT EXISTS idx_events_ts ON events(ts)`,
	`CREATE TABLE IF NOT EXISTS media_jobs (
		account   TEXT NOT NULL,
		chat_jid  TEXT NOT NULL,
		msg_id    TEXT NOT NULL,
		kind      TEXT NOT NULL,     -- which protobuf type proto holds
		proto     BLOB NOT NULL,
		attempts  INTEGER NOT NULL DEFAULT 0,
		last_error TEXT,
		next_try  INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (account, chat_jid, msg_id)
	)`,
	`CREATE TABLE IF NOT EXISTS orphan_media (
		account TEXT NOT NULL,
		path    TEXT NOT NULL,
		size    INTEGER,
		label   TEXT,
		PRIMARY KEY (account, path)
	)`,
	`CREATE TABLE IF NOT EXISTS backfill (
		-- Older history, asked for chat by chat from the owner's own phone
		-- (see internal/bridge/backfill.go). One row per chat once asked.
		account          TEXT NOT NULL,
		chat_jid         TEXT NOT NULL,
		asked_oldest_ts  INTEGER,           -- oldest message the last request named
		asked_at         INTEGER,
		rounds           INTEGER NOT NULL DEFAULT 0,
		no_progress      INTEGER NOT NULL DEFAULT 0, -- answered rounds that brought nothing older
		done             INTEGER NOT NULL DEFAULT 0, -- the phone has nothing older
		PRIMARY KEY (account, chat_jid)
	)`,
	`CREATE TABLE IF NOT EXISTS outbox (
		-- Version 2: one row per send request, sent or refused. The text is
		-- not kept here (only its hash, to catch double sends); a sent
		-- message is in messages like any other message the owner sends.
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		account     TEXT NOT NULL,
		chat_jid    TEXT NOT NULL,
		text_sha256 TEXT NOT NULL,
		text_len    INTEGER NOT NULL,
		reply_to    TEXT,
		msg_id      TEXT,              -- WhatsApp message id, set before sending
		status      TEXT NOT NULL,     -- sending, sent, refused, failed
		detail      TEXT,              -- why refused or failed; never message text
		requested_at INTEGER NOT NULL,
		sent_at     INTEGER
	)`,
	`CREATE INDEX IF NOT EXISTS idx_outbox_account_ts ON outbox(account, requested_at)`,
	`CREATE TABLE IF NOT EXISTS media_text (
		-- Version 4: what the media worker made of an attachment. A voice
		-- note's transcript, a document's text, and preview images (paths
		-- relative to the derived folder) the connector can show.
		account      TEXT NOT NULL,
		chat_jid     TEXT NOT NULL,
		msg_id       TEXT NOT NULL,
		status       TEXT NOT NULL,      -- done, empty, unsupported, failed: ...
		text_kind    TEXT,               -- transcript, text
		text         TEXT,
		language     TEXT,
		duration_s   REAL,
		pages        INTEGER,
		previews     TEXT,               -- JSON list of relative paths
		source_sha   TEXT,
		engine       TEXT,
		processed_at INTEGER NOT NULL,
		PRIMARY KEY (account, chat_jid, msg_id)
	)`,
	`CREATE TABLE IF NOT EXISTS imports (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		account     TEXT NOT NULL,
		label       TEXT NOT NULL,
		source_db   TEXT NOT NULL,
		started_at  INTEGER NOT NULL,
		finished_at INTEGER,
		rows_seen   INTEGER,
		rows_new    INTEGER,
		rows_merged INTEGER,
		media_ok    INTEGER,
		media_missing INTEGER,
		orphans     INTEGER
	)`,
}

var ftsSchema = []string{
	`CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(body, chat_name, sender_name, content='messages', content_rowid='rowid')`,
	`CREATE TRIGGER IF NOT EXISTS messages_fts_ai AFTER INSERT ON messages BEGIN
		INSERT INTO messages_fts(rowid, body, chat_name, sender_name) VALUES (new.rowid, new.body, new.chat_name, new.sender_name);
	END`,
	`CREATE TRIGGER IF NOT EXISTS messages_fts_ad AFTER DELETE ON messages BEGIN
		INSERT INTO messages_fts(messages_fts, rowid, body, chat_name, sender_name) VALUES ('delete', old.rowid, old.body, old.chat_name, old.sender_name);
	END`,
	`CREATE TRIGGER IF NOT EXISTS messages_fts_au AFTER UPDATE OF body, chat_name, sender_name ON messages BEGIN
		INSERT INTO messages_fts(messages_fts, rowid, body, chat_name, sender_name) VALUES ('delete', old.rowid, old.body, old.chat_name, old.sender_name);
		INSERT INTO messages_fts(rowid, body, chat_name, sender_name) VALUES (new.rowid, new.body, new.chat_name, new.sender_name);
	END`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS media_fts USING fts5(text, content='media_text', content_rowid='rowid')`,
	`CREATE TRIGGER IF NOT EXISTS media_fts_ai AFTER INSERT ON media_text BEGIN
		INSERT INTO media_fts(rowid, text) VALUES (new.rowid, new.text);
	END`,
	`CREATE TRIGGER IF NOT EXISTS media_fts_ad AFTER DELETE ON media_text BEGIN
		INSERT INTO media_fts(media_fts, rowid, text) VALUES ('delete', old.rowid, old.text);
	END`,
	`CREATE TRIGGER IF NOT EXISTS media_fts_au AFTER UPDATE OF text ON media_text BEGIN
		INSERT INTO media_fts(media_fts, rowid, text) VALUES ('delete', old.rowid, old.text);
		INSERT INTO media_fts(rowid, text) VALUES (new.rowid, new.text);
	END`,
}

func (s *Store) migrate(ctx context.Context) error {
	for _, q := range schema {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("schema: %w", err)
		}
	}
	// Full-text search needs the sqlite_fts5 build tag. Without it the log
	// still works; search falls back to LIKE.
	s.HasFTS = true
	for _, q := range ftsSchema {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			s.HasFTS = false
			break
		}
	}
	s.HasMedia, s.HasMediaFTS = true, s.HasFTS
	// Version 3: where a direct chat's name came from (contact, pushname, phone).
	var hasSource int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('chats') WHERE name = 'name_source'`).Scan(&hasSource); err != nil {
		return err
	}
	if hasSource == 0 {
		if _, err := s.DB.ExecContext(ctx, `ALTER TABLE chats ADD COLUMN name_source TEXT`); err != nil {
			return fmt.Errorf("schema: %w", err)
		}
		// Old direct-chat names may be the owner's own name (from the observer
		// import); drop them and rename from the log's push names. The
		// bridge then upgrades them to saved contact names when it starts.
		if _, err := s.DB.ExecContext(ctx, `UPDATE chats SET name = NULL WHERE kind = 'direct'`); err != nil {
			return err
		}
	}
	// Version 4 (sending files): what kind of attachment a send request
	// carried, its size and its hash. Never the file name or its content.
	for _, col := range []string{"file_kind TEXT", "file_sha256 TEXT", "file_size INTEGER", "op TEXT"} {
		var has int
		name := strings.Fields(col)[0]
		if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('outbox') WHERE name = ?`, name).Scan(&has); err != nil {
			return err
		}
		if has == 0 {
			if _, err := s.DB.ExecContext(ctx, `ALTER TABLE outbox ADD COLUMN `+col); err != nil {
				return fmt.Errorf("schema: %w", err)
			}
		}
	}
	if err := s.clearDirectChatNamesOnce(ctx); err != nil {
		return err
	}
	s.loadOwnNames(ctx)
	if hasSource == 0 {
		for _, a := range []string{"personal", "work"} {
			if _, err := s.BackfillDirectNames(ctx, a, nil); err != nil {
				return err
			}
		}
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO meta(k, v) VALUES ('schema_version', ?)
		ON CONFLICT(k) DO UPDATE SET v = excluded.v`, fmt.Sprint(schemaVersion))
	return err
}

// Event records something about the bridge's health. detail must never hold
// message content.
func (s *Store) Event(ctx context.Context, account, kind, detail string) {
	_, _ = s.DB.ExecContext(ctx, `INSERT INTO events(account, ts, kind, detail) VALUES (?, ?, ?, ?)`,
		nullStr(account), s.now(), kind, nullStr(detail))
}

// Account is a row of the accounts table.
type Account struct {
	Name         string
	JID          string
	LinkedAt     int64
	UnlinkedAt   int64
	BusinessName string
}

// Accounts lists the accounts that have been linked.
func (s *Store) Accounts(ctx context.Context) ([]Account, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT name, coalesce(jid,''), coalesce(linked_at,0), coalesce(unlinked_at,0), coalesce(business_name,'') FROM accounts ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		if err := rows.Scan(&a.Name, &a.JID, &a.LinkedAt, &a.UnlinkedAt, &a.BusinessName); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// LinkAccount records a successful pairing.
func (s *Store) LinkAccount(ctx context.Context, name, jid, businessName, platform string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO accounts(name, jid, linked_at, unlinked_at, business_name, platform)
		VALUES (?, ?, ?, NULL, ?, ?)
		ON CONFLICT(name) DO UPDATE SET jid = excluded.jid, linked_at = excluded.linked_at,
			unlinked_at = NULL, business_name = excluded.business_name, platform = excluded.platform`,
		name, jid, s.now(), nullStr(businessName), nullStr(platform))
	return err
}

// MarkUnlinked records that WhatsApp logged this device out.
func (s *Store) MarkUnlinked(ctx context.Context, name string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE accounts SET unlinked_at = ? WHERE name = ?`, s.now(), name)
	return err
}

// ChatKind derives the chat kind from a JID string.
func ChatKind(jid string) string {
	switch {
	case jid == "status@broadcast":
		return "status"
	case strings.HasSuffix(jid, "@g.us"):
		return "group"
	case strings.HasSuffix(jid, "@broadcast"):
		return "broadcast"
	case strings.HasSuffix(jid, "@newsletter"):
		return "newsletter"
	default:
		return "direct"
	}
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullInt(i int64) any {
	if i == 0 {
		return nil
	}
	return i
}

var errNoRows = sql.ErrNoRows

func isNoRows(err error) bool { return errors.Is(err, errNoRows) }
