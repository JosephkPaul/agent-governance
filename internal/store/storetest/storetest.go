// Package storetest opens throwaway databases for tests.
package storetest

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// PostgresEnv names the variable that holds a PostgreSQL URL. Tests that use
// Each also run against that server when it is set.
const PostgresEnv = "AGENTGOV_TEST_POSTGRES"

// Open returns an empty SQLite database that is removed after the test.
func Open(t testing.TB) *store.DB {
	t.Helper()
	return open(t, "sqlite:"+filepath.Join(t.TempDir(), "test.db"))
}

// Each runs a test on SQLite and, when configured, on PostgreSQL.
func Each(t *testing.T, fn func(*testing.T, *store.DB)) {
	t.Run("sqlite", func(t *testing.T) { fn(t, Open(t)) })
	if server := os.Getenv(PostgresEnv); server != "" {
		t.Run("postgres", func(t *testing.T) { fn(t, openPostgres(t, server)) })
	}
}

func open(t testing.TB, rawURL string) *store.DB {
	t.Helper()
	db, err := store.Open(context.Background(), rawURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close test database: %v", err)
		}
	})
	return db
}

// openPostgres gives each test its own schema on a shared server.
func openPostgres(t testing.TB, server string) *store.DB {
	t.Helper()
	admin, err := sql.Open("pgx", server)
	if err != nil {
		t.Fatal(err)
	}
	schema := strings.ToLower(ids.New("test"))
	if _, err := admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close()
	})
	u, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return open(t, u.String())
}
