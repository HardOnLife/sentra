package store

import (
	"database/sql"
	"fmt"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// Store encapsulates the embedded SQLite database handle for Sentra state.
type Store struct {
	db         *sql.DB
	socketsDir string
}

// Open initializes sentra.db in WAL mode, runs schema migrations, and seeds baseline state.
func Open(dbPath, socketsDir string) (*Store, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	// Single writer connection prevents SQLITE_BUSY contention across goroutines.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	}
	for _, pragma := range pragmas {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("execute %s: %w", pragma, err)
		}
	}

	s := &Store{
		db:         db,
		socketsDir: socketsDir,
	}

	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}

	if err := s.seedDefaults(); err != nil {
		_ = db.Close()
		return nil, err
	}

	return s, nil
}

// Close closes the underlying SQLite connection cleanly.
func (s *Store) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) migrate() error {
	schema := `
	CREATE TABLE IF NOT EXISTS projects (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		domain TEXT NOT NULL,
		path TEXT NOT NULL,
		framework TEXT NOT NULL,
		runtime_channel TEXT NOT NULL,
		db_mode TEXT NOT NULL DEFAULT 'sqlite',
		target_port INTEGER NOT NULL DEFAULT 0,
		https_enabled INTEGER NOT NULL DEFAULT 1,
		live_reload INTEGER NOT NULL DEFAULT 1,
		is_running INTEGER NOT NULL DEFAULT 1
	);

	CREATE TABLE IF NOT EXISTS runtimes (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		kind TEXT NOT NULL,
		channel TEXT NOT NULL UNIQUE,
		display_name TEXT NOT NULL,
		installed_version TEXT NOT NULL DEFAULT '',
		latest_version TEXT NOT NULL,
		previous_version TEXT NOT NULL DEFAULT '',
		installed INTEGER NOT NULL DEFAULT 0,
		worker_running INTEGER NOT NULL DEFAULT 0,
		worker_pid INTEGER NOT NULL DEFAULT 0,
		socket_path TEXT NOT NULL DEFAULT '',
		binary_path TEXT NOT NULL DEFAULT '',
		size_mb INTEGER NOT NULL DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS db_services (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		engine TEXT NOT NULL,
		port INTEGER NOT NULL DEFAULT 3306,
		socket_path TEXT NOT NULL DEFAULT '',
		is_initialized INTEGER NOT NULL DEFAULT 0,
		is_running INTEGER NOT NULL DEFAULT 0,
		pid INTEGER NOT NULL DEFAULT 0,
		memory_mb INTEGER NOT NULL DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS db_snapshots (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		project_name TEXT NOT NULL,
		db_engine TEXT NOT NULL,
		db_name TEXT NOT NULL,
		target_path TEXT NOT NULL DEFAULT '',
		filename TEXT NOT NULL,
		size_label TEXT NOT NULL,
		created_at TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS emails (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		sender TEXT NOT NULL,
		recipient TEXT NOT NULL,
		subject TEXT NOT NULL,
		body_text TEXT NOT NULL,
		raw_headers TEXT NOT NULL,
		received_at TEXT NOT NULL,
		is_read INTEGER NOT NULL DEFAULT 0
	);
	`

	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("apply database migrations: %w", err)
	}

	return nil
}

func (s *Store) seedDefaults() error {
	runtimeSeeds := []struct {
		kind        string
		channel     string
		displayName string
		latest      string
		socketPath  string
	}{
		{
			kind:        "php",
			channel:     "8.4",
			displayName: "PHP 8.4",
			latest:      "8.4.5",
			socketPath:  filepath.Join(s.socketsDir, "php-8.4.sock"),
		},
		{
			kind:        "php",
			channel:     "8.3",
			displayName: "PHP 8.3",
			latest:      "8.3.19",
			socketPath:  filepath.Join(s.socketsDir, "php-8.3.sock"),
		},
		{
			kind:        "composer",
			channel:     "composer-2",
			displayName: "Composer 2",
			latest:      "2.8.6",
			socketPath:  "",
		},
		{
			kind:        "node",
			channel:     "22",
			displayName: "Node.js 22 LTS",
			latest:      "22.14.0",
			socketPath:  "",
		},
	}

	for _, rt := range runtimeSeeds {
		_, err := s.db.Exec(`
			INSERT OR IGNORE INTO runtimes (kind, channel, display_name, latest_version, socket_path)
			VALUES (?, ?, ?, ?, ?)
		`, rt.kind, rt.channel, rt.displayName, rt.latest, rt.socketPath)
		if err != nil {
			return fmt.Errorf("seed runtime %s: %w", rt.channel, err)
		}
	}

	mariaSocket := filepath.Join(s.socketsDir, "mariadb.sock")
	_, err := s.db.Exec(`
		INSERT OR IGNORE INTO db_services (name, engine, port, socket_path)
		VALUES ('MariaDB', 'mariadb', 3306, ?)
	`, mariaSocket)
	if err != nil {
		return fmt.Errorf("seed MariaDB service row: %w", err)
	}

	return nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}