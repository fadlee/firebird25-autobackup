// Package store keeps configuration, job history and the backup catalog in
// SQLite.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Store is safe for concurrent use.
type Store struct{ db *sql.DB }

var migrations = []string{
	// 1
	`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
	CREATE TABLE destinations (
		id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, kind TEXT NOT NULL CHECK (kind IN ('local','s3')),
		config TEXT NOT NULL, secret BLOB, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
		deleted_at INTEGER NOT NULL DEFAULT 0);
	CREATE UNIQUE INDEX destinations_name ON destinations(name) WHERE deleted_at = 0;
	CREATE TABLE plans (
		id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE, enabled INTEGER NOT NULL,
		databases TEXT NOT NULL, cron TEXT NOT NULL, timezone TEXT NOT NULL DEFAULT '',
		verify_mode TEXT NOT NULL, verify_cron TEXT NOT NULL, catchup_hours INTEGER NOT NULL,
		timeout_minutes INTEGER NOT NULL, stale_hours INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
	CREATE TABLE plan_destinations (
		plan_id INTEGER NOT NULL REFERENCES plans(id) ON DELETE CASCADE,
		destination_id INTEGER NOT NULL REFERENCES destinations(id),
		retention TEXT NOT NULL, PRIMARY KEY (plan_id, destination_id));
	CREATE TABLE jobs (
		id INTEGER PRIMARY KEY AUTOINCREMENT, plan_id INTEGER NOT NULL DEFAULT 0, plan_name TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL, trigger TEXT NOT NULL, status TEXT NOT NULL, request TEXT NOT NULL,
		queued_at INTEGER NOT NULL, started_at INTEGER NOT NULL DEFAULT 0, finished_at INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '', log_path TEXT NOT NULL DEFAULT '');
	CREATE INDEX jobs_status ON jobs(status);
	CREATE TABLE job_items (
		id INTEGER PRIMARY KEY AUTOINCREMENT, job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
		database TEXT NOT NULL, status TEXT NOT NULL, gbak_exit INTEGER NOT NULL DEFAULT 0,
		size INTEGER NOT NULL DEFAULT 0, sha256 TEXT NOT NULL DEFAULT '', staging_ms INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '', results TEXT NOT NULL DEFAULT '[]');
	CREATE INDEX job_items_job ON job_items(job_id);
	CREATE TABLE backups (
		id INTEGER PRIMARY KEY AUTOINCREMENT, job_id INTEGER NOT NULL DEFAULT 0, plan_id INTEGER NOT NULL DEFAULT 0,
		database TEXT NOT NULL, destination_id INTEGER NOT NULL, key TEXT NOT NULL, size INTEGER NOT NULL,
		sha256 TEXT NOT NULL, created_at INTEGER NOT NULL, keep_forever INTEGER NOT NULL DEFAULT 0,
		imported INTEGER NOT NULL DEFAULT 0, verified_at INTEGER NOT NULL DEFAULT 0,
		verify_status TEXT NOT NULL DEFAULT '', verify_error TEXT NOT NULL DEFAULT '',
		deleted_at INTEGER NOT NULL DEFAULT 0);
	CREATE UNIQUE INDEX backups_object ON backups(destination_id, key) WHERE deleted_at = 0;
	CREATE INDEX backups_lookup ON backups(plan_id, database, destination_id);
	CREATE TABLE webhooks (
		id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE, kind TEXT NOT NULL, url TEXT NOT NULL DEFAULT '',
		secret BLOB, events TEXT NOT NULL, plan_ids TEXT NOT NULL, language TEXT NOT NULL DEFAULT '',
		enabled INTEGER NOT NULL);
	CREATE TABLE webhook_deliveries (
		id INTEGER PRIMARY KEY AUTOINCREMENT, webhook_id INTEGER NOT NULL REFERENCES webhooks(id) ON DELETE CASCADE,
		event TEXT NOT NULL, status_code INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '',
		attempt INTEGER NOT NULL, sent_at INTEGER NOT NULL);
	CREATE TABLE alert_state (key TEXT PRIMARY KEY, state TEXT NOT NULL, sent_at INTEGER NOT NULL);
	CREATE TABLE api_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, hash TEXT NOT NULL UNIQUE,
		created_at INTEGER NOT NULL, last_used_at INTEGER NOT NULL DEFAULT 0, revoked_at INTEGER NOT NULL DEFAULT 0);
	CREATE TABLE audit_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT, time INTEGER NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL,
		target TEXT NOT NULL DEFAULT '', details TEXT NOT NULL DEFAULT '', ip TEXT NOT NULL DEFAULT '');
	CREATE TABLE schedule_state (plan_id INTEGER NOT NULL, kind TEXT NOT NULL, last_fire INTEGER NOT NULL, PRIMARY KEY (plan_id, kind));
	CREATE TABLE sessions (token_hash TEXT PRIMARY KEY, username TEXT NOT NULL, csrf TEXT NOT NULL, expires_at INTEGER NOT NULL);`,
}

// Open opens or creates the database (mode 0600) and runs pending migrations.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o711); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	return s, nil
}

func (s *Store) migrate() error {
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var v int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("database version %d is newer than this binary", v)
	}
	for i := v; i < len(migrations); i++ {
		if _, err := tx.Exec(migrations[i]); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func when(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain data types are stored
	}
	return string(b)
}

type scanner interface{ Scan(...any) error }

func query[T any](s *Store, scan func(scanner) (T, error), q string, args ...any) ([]T, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func queryOne[T any](s *Store, scan func(scanner) (T, error), q string, args ...any) (T, error) {
	v, err := scan(s.db.QueryRow(q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	return v, err
}

func (s *Store) exec(q string, args ...any) error {
	_, err := s.db.Exec(q, args...)
	return err
}

// execOne fails with ErrNotFound when no row changed.
func (s *Store) execOne(q string, args ...any) error {
	r, err := s.db.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) insert(q string, args ...any) (int64, error) {
	r, err := s.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

// Setting returns the stored value, or def.
func (s *Store) Setting(key, def string) string {
	var v string
	if err := s.db.QueryRow("SELECT value FROM settings WHERE key = ?", key).Scan(&v); err != nil || v == "" {
		return def
	}
	return v
}

// SetSetting stores a value.
func (s *Store) SetSetting(key, value string) error {
	return s.exec("INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, value)
}

// Housekeeping deletes history older than cutoff and compacts the database.
// Rows of existing backups are never touched. It returns the log files of the
// deleted jobs.
func (s *Store) Housekeeping(cutoff time.Time) ([]string, error) {
	const old = "finished_at > 0 AND finished_at < ? AND status NOT IN ('queued','running')"
	logs, err := query(s, func(r scanner) (string, error) {
		var p string
		return p, r.Scan(&p)
	}, "SELECT log_path FROM jobs WHERE log_path != '' AND "+old, cutoff.Unix())
	if err != nil {
		return nil, err
	}
	for _, q := range []string{
		"DELETE FROM jobs WHERE " + old,
		"DELETE FROM webhook_deliveries WHERE sent_at < ?",
		"DELETE FROM audit_log WHERE time < ?",
		"DELETE FROM backups WHERE deleted_at > 0 AND deleted_at < ?",
	} {
		if err := s.exec(q, cutoff.Unix()); err != nil {
			return nil, err
		}
	}
	if err := s.exec("DELETE FROM sessions WHERE expires_at < ?", time.Now().Unix()); err != nil {
		return nil, err
	}
	if err := s.exec("PRAGMA optimize"); err != nil {
		return nil, err
	}
	return logs, s.exec("PRAGMA wal_checkpoint(TRUNCATE)")
}
