package index

import (
	"embed"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// migrate applies every migrations/NNNN_name.sql not yet recorded in
// schema_migrations, in numeric order, each in its own transaction. Schema
// changes go in a new numbered file rather than editing an old one.
func (idx *Index) migrate() error {
	if _, err := idx.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    integer PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	applied := map[int]bool{}
	rows, err := idx.db.Query(`SELECT version FROM schema_migrations`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)

	for _, name := range names {
		version, err := strconv.Atoi(strings.SplitN(name, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("migration %q: file name must start with a number", name)
		}
		if applied[version] {
			continue
		}
		body, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		if err := idx.applyMigration(version, string(body)); err != nil {
			return fmt.Errorf("migration %s: %w%s", name, err, extensionHint(err))
		}
	}
	return nil
}

func (idx *Index) applyMigration(version int, body string) error {
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(body); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations (version) VALUES ($1)`, version); err != nil {
		return err
	}
	return tx.Commit()
}

// extensionHint explains a migration that failed because an extension is
// missing or the database user may not create it. That's what a database
// supplied through DATABASE_URL without pgvector looks like on upgrade, and
// Postgres's own message doesn't say what to do about it. It returns "" for
// any other failure.
func extensionHint(err error) string {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || !strings.Contains(pgErr.Message, "extension") {
		return ""
	}
	// 0A000 "extension is not available" (not installed on the server),
	// 42501 "permission denied to create extension" (not a superuser).
	if pgErr.Code != "0A000" && pgErr.Code != "42501" {
		return ""
	}
	return " (Findo needs the Postgres extensions pg_trgm and pgvector. Install pgvector for this server," +
		" e.g. `brew install pgvector` or the postgresql-NN-pgvector package. If the database user may not" +
		" create extensions, run once as a superuser in this database:" +
		" CREATE EXTENSION IF NOT EXISTS vector; CREATE EXTENSION IF NOT EXISTS pg_trgm;)"
}
