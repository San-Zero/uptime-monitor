// Package dbtest creates temporary databases for the tests of other packages.
package dbtest

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/San-Zero/uptime-monitor/internal/database"
)

// New creates an empty database for one test and returns its URL. The test
// never touches the development database. Without the database settings the test
// is skipped, except in CI.
func New(t *testing.T) *url.URL {
	t.Helper()
	server, err := database.URL(os.Getenv)
	if err != nil {
		// A skipped test looks like a passed one, so CI must not skip it.
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skipf("needs a database: %v", err)
	}

	admin, err := pgx.Connect(t.Context(), server.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(context.Background()) })

	name := "test_" + strings.ToLower(rand.Text())
	if _, err := admin.Exec(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create the test database: %v", err)
	}
	t.Cleanup(func() {
		// t.Context() is already cancelled here. FORCE disconnects the
		// background workers of TimescaleDB.
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop the test database: %v", err)
		}
	})

	created := *server
	created.Path = name
	return &created
}

// Migrated is New with every migration applied.
func Migrated(t *testing.T) *url.URL {
	t.Helper()
	dbURL := New(t)
	m, err := database.NewMigrator(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if sourceErr, dbErr := m.Close(); sourceErr != nil || dbErr != nil {
			t.Errorf("close: %v, %v", sourceErr, dbErr)
		}
	}()
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	return dbURL
}
