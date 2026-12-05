package index

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestExtensionHintOnlyForAMissingOrForbiddenExtension(t *testing.T) {
	pg := func(code, msg string) error {
		return fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: code, Message: msg})
	}
	for name, err := range map[string]error{
		"not installed":     pg("0A000", `extension "vector" is not available`),
		"not allowed":       pg("42501", `permission denied to create extension "vector"`),
		"not allowed again": pg("42501", `permission denied to create extension "pg_trgm"`),
	} {
		h := extensionHint(err)
		if !strings.Contains(h, "pgvector") || !strings.Contains(h, "CREATE EXTENSION IF NOT EXISTS vector") {
			t.Errorf("%s: hint = %q, want it to name pgvector and the fix", name, h)
		}
	}
	for name, err := range map[string]error{
		"another privilege error": pg("42501", "permission denied for table settings"),
		"another feature error":   pg("0A000", "cannot drop a column from a view"),
		"syntax":                  pg("42601", `syntax error near "extension"`),
		"not a postgres error":    errors.New(`extension "vector" is not available`),
	} {
		if h := extensionHint(err); h != "" {
			t.Errorf("%s: hint = %q, want none", name, h)
		}
	}
}

// A database supplied through DATABASE_URL, used by a role that may not create
// extensions, is how an upgrade onto pgvector fails in practice: the error has
// to say what to install and run, not just "permission denied".
func TestMigrationExplainsPgvectorWhenTheRoleCannotCreateIt(t *testing.T) {
	base := os.Getenv("FINDO_TEST_DSN")
	if base == "" {
		t.Skip("FINDO_TEST_DSN not set; run `make test`")
	}
	if strings.Contains(base, "://") {
		t.Skip("needs a key=value FINDO_TEST_DSN to swap the user and database")
	}
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "findo_t_" + hex.EncodeToString(b[:])
	if _, err := admin.Exec(`CREATE ROLE ` + name + ` LOGIN`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(`DROP ROLE ` + name) })
	if _, err := admin.Exec(`CREATE DATABASE ` + name + ` OWNER ` + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(`DROP DATABASE ` + name + ` WITH (FORCE)`) })

	var parts []string
	for _, f := range strings.Fields(base) {
		if !strings.HasPrefix(f, "dbname=") && !strings.HasPrefix(f, "user=") {
			parts = append(parts, f)
		}
	}
	idx, err := Open(strings.Join(append(parts, "dbname="+name, "user="+name), " "))
	if err == nil {
		idx.Close()
		t.Fatal("Open succeeded for a role that may not create the vector extension")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("err = %v, want Postgres's permission error kept in the chain", err)
	}
	for _, want := range []string{"0007_embeddings.sql", "pgvector", "CREATE EXTENSION IF NOT EXISTS vector"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention %q", err, want)
		}
	}
}
