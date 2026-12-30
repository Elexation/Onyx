package database

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/ncruces/go-sqlite3/driver"
	"github.com/ncruces/go-sqlite3/ext/fts5"
)

func Open(dbPath string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0700); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}

	dsn := buildDSN(dbPath)
	slog.Info("opening database", "path", dbPath)

	db, err := driver.Open(dsn, fts5.Register)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// WAL allows concurrent readers alongside the single writer; one connection
	// serialized every session lookup behind FTS batch transactions (visible as
	// upload jitter during rescans). Writes still serialize inside SQLite, and
	// the DSN's busy_timeout absorbs writer contention.
	db.SetMaxOpenConns(4)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	// Holds the password hash; SQLite gives its side files the same mode
	if err := os.Chmod(dbPath, 0600); err != nil {
		slog.Warn("could not make the database private", "path", dbPath, "error", err)
	}

	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}

	slog.Info("database ready")
	return db, nil
}

func buildDSN(dbPath string) string {
	pragmas := []string{
		"busy_timeout(10000)",
		"journal_mode(WAL)",
		"synchronous(normal)",
		"temp_store(memory)",
		"cache_size(-64000)",
		"foreign_keys(ON)",
	}

	// Escape the path: in a file: URI, "#", "?" and "%HH" would open a different database
	var b strings.Builder
	b.WriteString("file:")
	b.WriteString((&url.URL{Path: filepath.ToSlash(dbPath)}).EscapedPath())
	for i, p := range pragmas {
		if i == 0 {
			b.WriteByte('?')
		} else {
			b.WriteByte('&')
		}
		b.WriteString("_pragma=")
		b.WriteString(p)
	}
	return b.String()
}
