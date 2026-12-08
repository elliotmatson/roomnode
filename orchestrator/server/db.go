package server

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, registers "sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS devices (
	id TEXT PRIMARY KEY,
	key_hash TEXT NOT NULL UNIQUE,
	status_json TEXT NOT NULL DEFAULT '{}',
	groups_json TEXT NOT NULL DEFAULT '[]',
	config_json TEXT NOT NULL DEFAULT '{}',
	applied_version TEXT NOT NULL DEFAULT '',
	config_error TEXT NOT NULL DEFAULT '',
	last_seen INTEGER NOT NULL DEFAULT 0,
	enrolled_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS enrollment_tokens (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	token_hash TEXT NOT NULL UNIQUE,
	label TEXT NOT NULL DEFAULT '',
	reusable INTEGER NOT NULL DEFAULT 0,
	groups_json TEXT NOT NULL DEFAULT '[]',
	expires_at INTEGER NOT NULL DEFAULT 0,
	used_at INTEGER,
	uses INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS groups (
	name TEXT PRIMARY KEY,
	priority INTEGER NOT NULL DEFAULT 0,
	config_json TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS admin_tokens (
	hash TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS content (
	name TEXT PRIMARY KEY,
	size INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	content_type TEXT NOT NULL,
	uploaded_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS releases (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	version TEXT NOT NULL,
	bundle_url TEXT NOT NULL,
	sha256 TEXT NOT NULL DEFAULT '',
	notes TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS rollouts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	release_id INTEGER NOT NULL REFERENCES releases(id),
	group_name TEXT NOT NULL DEFAULT '',
	stages_json TEXT NOT NULL,
	stage INTEGER NOT NULL DEFAULT 0,
	failure_threshold REAL NOT NULL,
	state TEXT NOT NULL DEFAULT 'active',
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS update_results (
	rollout_id INTEGER NOT NULL,
	device_id TEXT NOT NULL,
	status TEXT NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (rollout_id, device_id)
);
`

func openDB(path string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One writer keeps SQLite simple; the orchestrator's load is tiny.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return db, nil
}
