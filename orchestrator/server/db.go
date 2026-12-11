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

// migrations upgrade a database created by schema (version 0) in place.
// migrations[i] takes the DB to PRAGMA user_version i+1. Append only; never
// edit a released migration.
var migrations = []string{
	// 1: OIDC user on sessions, device names, settings schema, command channel.
	`ALTER TABLE admin_tokens ADD COLUMN user TEXT NOT NULL DEFAULT '';
	ALTER TABLE devices ADD COLUMN label TEXT NOT NULL DEFAULT '';
	ALTER TABLE devices ADD COLUMN schema_json TEXT NOT NULL DEFAULT '';
	ALTER TABLE devices ADD COLUMN schema_hash TEXT NOT NULL DEFAULT '';
	CREATE TABLE IF NOT EXISTS commands (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		device_id TEXT NOT NULL,
		type TEXT NOT NULL,
		args_json TEXT NOT NULL DEFAULT '{}',
		state TEXT NOT NULL DEFAULT 'queued',
		message TEXT NOT NULL DEFAULT '',
		created_by TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		sent_at INTEGER NOT NULL DEFAULT 0,
		done_at INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS commands_device ON commands(device_id, state, id);`,
	// 2: "sign out everywhere" (session generation), the OIDC subject behind
	// a session, and retry-safe enrollment (the device's enrollment nonce and
	// the token it used, kept until its first heartbeat).
	`ALTER TABLE admin_tokens ADD COLUMN gen INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE admin_tokens ADD COLUMN subject TEXT NOT NULL DEFAULT '';
	ALTER TABLE devices ADD COLUMN enroll_nonce TEXT NOT NULL DEFAULT '';
	ALTER TABLE devices ADD COLUMN enroll_token_id INTEGER NOT NULL DEFAULT 0;`,
	// 3: presentations (slides rooms play on their own).
	`CREATE TABLE IF NOT EXISTS presentations (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		slides_json TEXT NOT NULL DEFAULT '[]',
		updated_at INTEGER NOT NULL
	);`,
	// 4: profiles replace group settings. Groups become tags (the groups
	// table only lists tag names now); a group with settings becomes a
	// profile for its tag, in the same order (higher priority first).
	`CREATE TABLE IF NOT EXISTS profiles (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		position INTEGER NOT NULL,
		config_json TEXT NOT NULL DEFAULT '{}',
		tags_json TEXT NOT NULL DEFAULT '[]',
		rooms_json TEXT NOT NULL DEFAULT '[]'
	);
	INSERT INTO profiles(id,name,position,config_json,tags_json)
		SELECT lower(hex(randomblob(6))), name, ROW_NUMBER() OVER (ORDER BY priority DESC, name DESC), config_json, json_array(name)
		FROM groups WHERE config_json NOT IN ('', '{}');
	UPDATE groups SET config_json='{}', priority=0;`,
	// 5: what the library knows about a video (length, codec, problems).
	`ALTER TABLE content ADD COLUMN media_json TEXT NOT NULL DEFAULT '';`,
	// 6: remote links (a phone controls a room, or every room with a tag
	// or in a profile, until the link ends).
	`CREATE TABLE IF NOT EXISTS remote_links (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		kind TEXT NOT NULL,
		target TEXT NOT NULL,
		token_hash TEXT NOT NULL UNIQUE,
		name TEXT NOT NULL DEFAULT '',
		created_by TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		revoked_at INTEGER NOT NULL DEFAULT 0,
		used_at INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS remote_links_target ON remote_links(kind,target);`,
	// 7: presentation tags (rooms with one of them get it ahead of time).
	`ALTER TABLE presentations ADD COLUMN tags_json TEXT NOT NULL DEFAULT '[]';`,
	// 8: how a presentation plays (seconds per picture, transition, advance).
	`ALTER TABLE presentations ADD COLUMN options_json TEXT NOT NULL DEFAULT '{}';`,
}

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
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// migrate applies the migrations the DB hasn't had yet, each in its own
// transaction together with the version bump.
func migrate(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return fmt.Errorf("migrate: read version: %w", err)
	}
	for i := v; i < len(migrations); i++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migrate to v%d: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version=%d`, i+1)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migrate to v%d: %w", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migrate to v%d: %w", i+1, err)
		}
	}
	return nil
}
