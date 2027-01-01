package main

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/San-Zero/uptime-monitor/internal/account"
	"github.com/San-Zero/uptime-monitor/internal/database/dbtest"
)

func TestMain(m *testing.M) {
	account.LowerBcryptCostForTests()
	m.Run()
}

// typed returns a readPassword that answers with the given lines.
func typed(lines ...string) func(string) (string, error) {
	return func(string) (string, error) {
		line := lines[0]
		lines = lines[1:]
		return line, nil
	}
}

func TestParseRefusesWrongArguments(t *testing.T) {
	for _, args := range [][]string{nil, {"create"}, {"delete", "mark"}, {"create", "mark", "a password"}} {
		if _, err := parse(args); err == nil {
			t.Errorf("%q: got no error", args)
		}
	}
}

func TestExecute(t *testing.T) {
	dbURL := dbtest.Migrated(t)
	conn, err := pgx.Connect(t.Context(), dbURL.String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	hash := func() string {
		t.Helper()
		var hash string
		// The sum of no rows is NULL, so an empty table gives "".
		if err := conn.QueryRow(t.Context(), `SELECT coalesce(string_agg(password_hash, ','), '') FROM users`).Scan(&hash); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	run := func(name string, lines ...string) error {
		t.Helper()
		cmd, err := parse([]string{name, "mark"})
		if err != nil {
			t.Fatal(err)
		}
		return cmd.execute(t.Context(), dbURL, typed(lines...))
	}

	if err := run("create", "correct horse battery", "correct horse batterx"); err == nil {
		t.Error("two different passwords: got no error")
	}
	if hash() != "" {
		t.Fatal("two different passwords created an account")
	}

	if err := run("create", "correct horse battery", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	created := hash()
	if created == "" {
		t.Fatal("create added no account")
	}

	if err := run("set-password", "staple battery horse", "staple battery horse"); err != nil {
		t.Fatal(err)
	}
	if hash() == created {
		t.Error("set-password did not change the password")
	}
}
