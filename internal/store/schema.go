package store

import (
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

type Store struct {
	db            *sql.DB
	hasTriageCols bool
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}

	u := url.URL{
		Scheme:   "file",
		Path:     path,
		RawQuery: "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := migrateTriageColumns(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := migrateExtensionInstallColumns(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, hasTriageCols: true}, nil
}

// OpenReadOnlyIfExists opens an existing SQLite archive in pure read-only mode without creating files or running DDL.
// Returns (nil, nil) when the database file has not been initialized yet.
func OpenReadOnlyIfExists(path string) (*Store, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	u := url.URL{
		Scheme:   "file",
		Path:     path,
		RawQuery: "mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='sessions'`).Scan(&count); err != nil {
		_ = db.Close()
		return nil, err
	}
	if count == 0 {
		_ = db.Close()
		return nil, nil
	}
	hasTriage, err := detectTriageColumns(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, hasTriageCols: hasTriage}, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

const schemaSQL = `
BEGIN IMMEDIATE;

CREATE TABLE IF NOT EXISTS web_accounts (
	provider       TEXT NOT NULL,
	account_key    TEXT NOT NULL,
	label          TEXT NOT NULL DEFAULT '',
	scope          TEXT NOT NULL DEFAULT '',
	domain         TEXT NOT NULL DEFAULT '',
	inject_mode    TEXT NOT NULL DEFAULT '' CHECK (inject_mode IN ('', 'auto', 'manual', 'off')),
	compile_policy TEXT NOT NULL DEFAULT '' CHECK (compile_policy IN ('', 'compile', 'archive_only')),
	discovered     INTEGER NOT NULL DEFAULT 0,
	updated_at_ms  INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (provider, account_key)
);

INSERT OR IGNORE INTO web_accounts (
	provider, account_key, label, scope, domain, inject_mode, compile_policy, discovered, updated_at_ms
) VALUES ('*', '*', '', 'workspace:general', '', 'manual', 'compile', 0, 0);

CREATE TABLE IF NOT EXISTS sessions (
	session_key     TEXT PRIMARY KEY,
	rev             INTEGER UNIQUE NOT NULL,
	provider        TEXT NOT NULL,
	conv_id         TEXT NOT NULL,
	account_key     TEXT NOT NULL,
	parent_key      TEXT NOT NULL DEFAULT '',
	is_spawned      INTEGER NOT NULL DEFAULT 0,
	kind            TEXT NOT NULL,
	status          TEXT NOT NULL DEFAULT '',
	title           TEXT NOT NULL DEFAULT '',
	model           TEXT NOT NULL DEFAULT '',
	scope_hint      TEXT NOT NULL,
	domain_hint     TEXT NOT NULL,
	compile_policy  TEXT NOT NULL,
	message_count   INTEGER NOT NULL,
	tool_call_count INTEGER NOT NULL,
	created_at_ms   INTEGER NOT NULL,
	updated_at_ms   INTEGER NOT NULL,
	projected_rev   INTEGER NOT NULL DEFAULT 0,
	projected_path  TEXT NOT NULL DEFAULT '',
	raw_hash        TEXT NOT NULL,
	triage_state    TEXT NOT NULL DEFAULT 'pending_triage',
	h8c_key         TEXT NOT NULL DEFAULT '',
	h8c_rev         INTEGER NOT NULL DEFAULT 0,
	h8c_synced_at   INTEGER NOT NULL DEFAULT 0,
	h8c_last_error  TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_sessions_updated ON sessions (updated_at_ms DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_parent  ON sessions (parent_key);

CREATE TABLE IF NOT EXISTS messages (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	session_key      TEXT NOT NULL REFERENCES sessions(session_key) ON DELETE CASCADE,
	turn_key         TEXT NOT NULL,
	seq              INTEGER NOT NULL,
	role             TEXT NOT NULL,
	is_approval_echo INTEGER NOT NULL DEFAULT 0,
	text             TEXT NOT NULL,
	thinking         TEXT NOT NULL DEFAULT '',
	calls_json       TEXT NOT NULL DEFAULT '[]',
	artifacts_json   TEXT NOT NULL DEFAULT '[]',
	model            TEXT NOT NULL DEFAULT '',
	created_at_ms    INTEGER NOT NULL DEFAULT 0,
	sidechain        TEXT NOT NULL DEFAULT '',
	UNIQUE (session_key, turn_key),
	UNIQUE (session_key, seq)
);

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
	text,
	thinking,
	content='messages',
	content_rowid='id',
	tokenize='trigram case_sensitive 0'
);

CREATE TRIGGER IF NOT EXISTS trg_messages_ai AFTER INSERT ON messages BEGIN
	INSERT INTO messages_fts(rowid, text, thinking) VALUES (new.id, new.text, new.thinking);
END;

CREATE TRIGGER IF NOT EXISTS trg_messages_ad AFTER DELETE ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, text, thinking) VALUES ('delete', old.id, old.text, old.thinking);
END;

CREATE TRIGGER IF NOT EXISTS trg_messages_au AFTER UPDATE OF text, thinking ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, text, thinking) VALUES ('delete', old.id, old.text, old.thinking);
	INSERT INTO messages_fts(rowid, text, thinking) VALUES (new.id, new.text, new.thinking);
END;

CREATE TABLE IF NOT EXISTS subsession_queue (
	provider      TEXT NOT NULL,
	child_id      TEXT NOT NULL,
	parent_key    TEXT NOT NULL,
	account_key   TEXT NOT NULL,
	state         TEXT NOT NULL CHECK (state IN ('pending', 'done', 'not_found')),
	attempts      INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (provider, child_id)
);

CREATE TABLE IF NOT EXISTS sync_cursors (
	provider          TEXT NOT NULL,
	account_key       TEXT NOT NULL,
	stream            TEXT NOT NULL,
	watermark_ms      INTEGER NOT NULL DEFAULT 0,
	cooldown_until_ms INTEGER NOT NULL DEFAULT 0,
	status            TEXT NOT NULL DEFAULT 'idle',
	last_error        TEXT NOT NULL DEFAULT '',
	updated_at_ms     INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (provider, account_key, stream)
);

CREATE TABLE IF NOT EXISTS session_tokens (
	token_hash    TEXT PRIMARY KEY,
	created_at_ms INTEGER NOT NULL,
	expires_at_ms INTEGER NOT NULL,
	last_seen_ms  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS extension_installs (
	install_id    TEXT PRIMARY KEY,
	browser_id    TEXT NOT NULL DEFAULT '',
	browser_label TEXT NOT NULL DEFAULT '',
	version       TEXT NOT NULL DEFAULT '',
	enabled       INTEGER NOT NULL DEFAULT 1,
	revoked       INTEGER NOT NULL DEFAULT 0,
	paired_at_ms  INTEGER NOT NULL DEFAULT 0,
	last_seen_ms  INTEGER NOT NULL DEFAULT 0
);

COMMIT;
`
