package db

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// DB wraps a SQLite WAL database with serialized writes to avoid SQLITE_BUSY
// under concurrent web requests, Telegram polling, and AI generation jobs.
type DB struct {
	sqlDB   *sql.DB
	writeMu sync.Mutex
}

// Open initializes the SQLite database at path, applies WAL/FTS5 pragmas, and
// runs embedded schema migrations idempotently.
func Open(path string) (*DB, error) {
	dsn := fmt.Sprintf(
		"file:%s?_pragma=journal_mode(WAL)&_pragma=auto_vacuum(INCREMENTAL)&_pragma=busy_timeout(10000)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-64000)&_pragma=temp_store(MEMORY)",
		filepath.ToSlash(path),
	)
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	sqlDB.SetMaxOpenConns(8)
	sqlDB.SetMaxIdleConns(4)
	sqlDB.SetConnMaxLifetime(30 * time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	d := &DB{sqlDB: sqlDB}
	if err := d.migrate(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return d, nil
}

func (d *DB) Close() error {
	return d.sqlDB.Close()
}

func (d *DB) SQL() *sql.DB {
	return d.sqlDB
}

func (d *DB) Ping(ctx context.Context) error {
	return d.sqlDB.PingContext(ctx)
}

// WithWriteTx executes fn inside a serialized transaction.
func (d *DB) WithWriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	tx, err := d.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// WithWriteLock serializes direct write statements outside an explicit tx.
func (d *DB) WithWriteLock(fn func() error) error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	return fn()
}

func (d *DB) migrate(ctx context.Context) error {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return fmt.Errorf("read migrations dir: %w", err)
	}
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if _, err := d.sqlDB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".sql" {
			continue
		}
		var exists int
		_ = d.sqlDB.QueryRowContext(ctx, `SELECT 1 FROM schema_migrations WHERE name = ?`, entry.Name()).Scan(&exists)
		if exists == 1 {
			continue
		}
		sqlBytes, err := migrationsFS.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return fmt.Errorf("read migration %s: %w", entry.Name(), err)
		}
		if _, err := d.sqlDB.ExecContext(ctx, string(sqlBytes)); err != nil {
			return fmt.Errorf("apply migration %s: %w", entry.Name(), err)
		}
		if _, err := d.sqlDB.ExecContext(ctx, `INSERT INTO schema_migrations(name, applied_at) VALUES(?, ?)`, entry.Name(), time.Now().UTC().Format(time.RFC3339)); err != nil {
			return fmt.Errorf("record migration %s: %w", entry.Name(), err)
		}
	}
	return nil
}

// GetConfig returns a value from app_config or fallback if missing.
func (d *DB) GetConfig(ctx context.Context, key, fallback string) string {
	var val string
	err := d.sqlDB.QueryRowContext(ctx, `SELECT value FROM app_config WHERE key = ?`, key).Scan(&val)
	if err != nil {
		return fallback
	}
	return val
}

// SetConfig persists a key/value pair in app_config.
func (d *DB) SetConfig(ctx context.Context, key, value string) error {
	return d.WithWriteLock(func() error {
		_, err := d.sqlDB.ExecContext(
			ctx,
			`INSERT INTO app_config(key, value, updated_at) VALUES(?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			key, value, time.Now().UTC().Format(time.RFC3339),
		)
		return err
	})
}

// GetAllConfig returns every stored key/value pair in app_config.
func (d *DB) GetAllConfig(ctx context.Context) (map[string]string, error) {
	rows, err := d.sqlDB.QueryContext(ctx, `SELECT key, value FROM app_config`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// Backup writes a consistent hot snapshot of SQLite to targetPath via VACUUM INTO.
func (d *DB) Backup(ctx context.Context, targetPath string) error {
	return d.WithWriteLock(func() error {
		_, err := d.sqlDB.ExecContext(ctx, `VACUUM INTO ?`, targetPath)
		return err
	})
}
