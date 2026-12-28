package database

import (
	"context"
	"crypto/rand"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/golang-migrate/migrate/v4"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// newDatabase creates an empty database for one test and returns its URL. The
// test never touches the development database.
func newDatabase(t *testing.T) *url.URL {
	t.Helper()
	server, err := URL(os.Getenv)
	if err != nil {
		// A skipped test looks like a passed one, so CI must not skip it.
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skipf("needs a database: %v", err)
	}

	admin := connect(t, server)
	name := "test_" + strings.ToLower(rand.Text())
	exec(t, admin, "CREATE DATABASE "+name)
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

func connect(t *testing.T, dbURL *url.URL) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), dbURL.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

func exec(t *testing.T, conn *pgx.Conn, sql string) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func queryInt(t *testing.T, conn *pgx.Conn, sql string) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(t.Context(), sql).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func closeMigrator(t *testing.T, m *migrate.Migrate) {
	t.Helper()
	if sourceErr, dbErr := m.Close(); sourceErr != nil || dbErr != nil {
		t.Errorf("close: %v, %v", sourceErr, dbErr)
	}
}

// migrated returns a connection to a new database with every migration applied.
func migrated(t *testing.T) *pgx.Conn {
	t.Helper()
	dbURL := newDatabase(t)
	m, err := NewMigrator(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer closeMigrator(t, m)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	if err := m.Up(); !errors.Is(err, migrate.ErrNoChange) {
		t.Errorf("the second Up returned %v, want ErrNoChange", err)
	}
	return connect(t, dbURL)
}

func TestMigrationsEnforceTheSchemaRules(t *testing.T) {
	conn := migrated(t)
	// Site 1 has an open outage, site 2 has none.
	exec(t, conn, `
		INSERT INTO users (login_name, password_hash, created_at) VALUES ('owner', 'x', now());
		INSERT INTO sites (user_id, name, url, created_at) VALUES
			(1, 'one', 'https://one.example/', now()),
			(1, 'two', 'https://two.example/', now());
		INSERT INTO site_states (site_id, status, consecutive_failures, next_check_at) VALUES (1, 'down', 2, now());
		INSERT INTO check_results (site_id, scheduled_at, checked_at, outcome) VALUES
			(1, '2026-12-28 10:00Z', '2026-12-28 10:00Z', 'failure');
		INSERT INTO outages (site_id, started_at, cause) VALUES (1, '2026-12-28 10:00Z', 'timeout');
		INSERT INTO notifications (outage_id, kind, channel, status, created_at) VALUES
			(1, 'down', 'discord', 'pending', now())`)

	const unique, check, foreignKey = "23505", "23514", "23503"
	tests := []struct {
		name, sql, code string
	}{
		{"same login name", `INSERT INTO users (login_name, password_hash, created_at) VALUES ('owner', 'y', now())`, unique},
		{"same URL for one user", `INSERT INTO sites (user_id, name, url, created_at) VALUES (1, 'again', 'https://one.example/', now())`, unique},
		{"unknown site status", `UPDATE site_states SET status = 'broken'`, check},
		{"negative failure count", `UPDATE site_states SET consecutive_failures = -1`, check},
		{"same check twice", `INSERT INTO check_results (site_id, scheduled_at, checked_at, outcome) VALUES (1, '2026-12-28 10:00Z', '2026-12-28 10:02Z', 'success')`, unique},
		{"unknown outcome", `INSERT INTO check_results (site_id, scheduled_at, checked_at, outcome) VALUES (1, now(), now(), 'maybe')`, check},
		{"result of a missing site", `INSERT INTO check_results (site_id, scheduled_at, checked_at, outcome) VALUES (99, now(), now(), 'success')`, foreignKey},
		{"second open outage", `INSERT INTO outages (site_id, started_at, cause) VALUES (1, now(), '500')`, unique},
		{"end before start", `UPDATE outages SET ended_at = started_at - interval '1 second', end_reason = 'recovered'`, check},
		{"end without a reason", `UPDATE outages SET ended_at = started_at`, check},
		{"reason without an end", `UPDATE outages SET end_reason = 'recovered'`, check},
		{"same notification twice", `INSERT INTO notifications (outage_id, kind, channel, status, created_at) VALUES (1, 'down', 'discord', 'pending', now())`, unique},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := conn.Exec(t.Context(), tt.sql)
			// errors.As looks for a PostgreSQL error inside err and stores it.
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != tt.code {
				t.Errorf("got error %v, want code %s", err, tt.code)
			}
		})
	}

	t.Run("new outage after the first one ended", func(t *testing.T) {
		exec(t, conn, `UPDATE outages SET ended_at = started_at, end_reason = 'recovered'`)
		exec(t, conn, `INSERT INTO outages (site_id, started_at, cause) VALUES (1, now(), '500')`)
	})
}

func TestMigrationsCreateTheQueuesAndPolicies(t *testing.T) {
	conn := migrated(t)

	for _, queue := range []string{"checks", "notifications"} {
		exec(t, conn, "SELECT pgmq.send('"+queue+"', '{}')")
	}

	const jobs = "SELECT count(*) FROM timescaledb_information.jobs WHERE "
	if n := queryInt(t, conn, jobs+`proc_name = 'policy_retention' AND config->>'drop_after' = '35 days'`); n != 2 {
		t.Errorf("got %d retention policies of 35 days, want 2", n)
	}
	if n := queryInt(t, conn, jobs+`proc_name = 'policy_refresh_continuous_aggregate'
		AND schedule_interval = '1 hour' AND config->>'start_offset' = '3 days' AND config->>'end_offset' = '01:00:00'`); n != 1 {
		t.Errorf("got %d matching refresh policies, want 1", n)
	}
	if n := queryInt(t, conn, `SELECT count(*) FROM timescaledb_information.dimensions
		WHERE hypertable_name = 'check_results' AND time_interval = '1 day'`); n != 1 {
		t.Errorf("got %d dimensions with chunks of one day, want 1", n)
	}
}

func TestHourlyStatsLeaveOutUnknown(t *testing.T) {
	conn := migrated(t)
	exec(t, conn, `
		INSERT INTO users (login_name, password_hash, created_at) VALUES ('owner', 'x', now());
		INSERT INTO sites (user_id, name, url, created_at) VALUES (1, 'one', 'https://one.example/', now());
		INSERT INTO check_results (site_id, scheduled_at, checked_at, outcome)
		SELECT 1, date_trunc('hour', now()) - interval '10 days' + n * interval '1 minute', now(),
			CASE WHEN n < 3 THEN 'success' WHEN n < 5 THEN 'failure' ELSE 'unknown' END
		FROM generate_series(0, 9) AS n`)
	// These results are older than the 3 days of the policy, so its background
	// job does not refresh the same hours at the same time as this call.
	exec(t, conn, `CALL refresh_continuous_aggregate('hourly_stats', now() - interval '11 days', now() - interval '9 days')`)

	var success, failure int
	if err := conn.QueryRow(t.Context(), `SELECT success_count, failure_count FROM hourly_stats`).Scan(&success, &failure); err != nil {
		t.Fatal(err)
	}
	if success != 3 || failure != 2 {
		t.Errorf("got %d successes and %d failures, want 3 and 2", success, failure)
	}
}

func TestFailedMigrationBlocksUntilForced(t *testing.T) {
	dbURL := newDatabase(t)
	up := func(sql string) error {
		m, err := newMigrator(dbURL, fstest.MapFS{
			"migrations/000001_first.up.sql":  {Data: []byte("CREATE TABLE first (id int)")},
			"migrations/000002_second.up.sql": {Data: []byte(sql)},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer closeMigrator(t, m)
		return m.Up()
	}
	const fixed = "CREATE TABLE second (id int)"

	if err := up("CREATE TABLE second (id int); SELECT 1/0;"); err == nil {
		t.Fatal("the broken migration returned no error")
	}
	conn := connect(t, dbURL)
	if n := queryInt(t, conn, "SELECT count(*) FROM pg_tables WHERE tablename = 'second'"); n != 0 {
		t.Error("the first statement of the broken migration was not rolled back")
	}

	// Correcting the file is not enough.
	var dirty migrate.ErrDirty
	if err := up(fixed); !errors.As(err, &dirty) || dirty.Version != 2 {
		t.Fatalf("got error %v, want dirty version 2", err)
	}

	m, err := newMigrator(dbURL, fstest.MapFS{"migrations/000001_first.up.sql": {}})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Force(1); err != nil {
		t.Fatal(err)
	}
	closeMigrator(t, m)
	if err := up(fixed); err != nil {
		t.Errorf("after force: %v", err)
	}
}
