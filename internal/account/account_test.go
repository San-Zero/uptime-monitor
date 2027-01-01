package account

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/San-Zero/uptime-monitor/internal/database/dbtest"
)

const (
	oldPassword = "correct horse battery"
	newPassword = "staple battery horse"
)

// TestMain runs instead of the tests, and starts them with m.Run. The race
// detector makes bcrypt so slow that the real cost would take most of a minute.
func TestMain(m *testing.M) {
	bcryptCost = bcrypt.MinCost
	m.Run()
}

func newDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	db, err := pgxpool.New(t.Context(), dbtest.Migrated(t).String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

func create(t *testing.T, db *pgxpool.Pool, name string) {
	t.Helper()
	if err := Create(t.Context(), db, name, oldPassword); err != nil {
		t.Fatal(err)
	}
}

// passwordIs reports whether password is the one stored for name.
func passwordIs(t *testing.T, db *pgxpool.Pool, name, password string) bool {
	t.Helper()
	var hash string
	if err := db.QueryRow(t.Context(), `SELECT password_hash FROM users WHERE login_name = $1`, name).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(hash, password) {
		t.Fatal("the password itself is stored")
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

func count(t *testing.T, db *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCreateKeepsTheAccountThatHasTheName(t *testing.T) {
	db := newDB(t)
	create(t, db, "mark")

	if err := Create(t.Context(), db, "mark", newPassword); !errors.Is(err, ErrNameTaken) {
		t.Errorf("got error %v, want ErrNameTaken", err)
	}
	if !passwordIs(t, db, "mark", oldPassword) {
		t.Error("the second create changed the password")
	}
	if n := count(t, db, `SELECT count(*) FROM users`); n != 1 {
		t.Errorf("got %d accounts, want 1", n)
	}
}

func TestSetPasswordEndsOnlyTheSessionsOfThatAccount(t *testing.T) {
	db := newDB(t)
	create(t, db, "mark")
	create(t, db, "other")
	_, err := db.Exec(t.Context(), `
		INSERT INTO sessions (token_hash, user_id, created_at, expires_at)
		SELECT login_name || n, id, now(), now() + interval '7 days'
		FROM users, generate_series(1, 2) AS n`)
	if err != nil {
		t.Fatal(err)
	}

	if err := SetPassword(t.Context(), db, "mark", newPassword); err != nil {
		t.Fatal(err)
	}

	if passwordIs(t, db, "mark", oldPassword) || !passwordIs(t, db, "mark", newPassword) {
		t.Error("the new password did not replace the old one")
	}
	if !passwordIs(t, db, "other", oldPassword) {
		t.Error("the password of the other account changed")
	}
	const sessions = `SELECT count(*) FROM sessions JOIN users ON users.id = user_id WHERE login_name = $1`
	if n := count(t, db, sessions, "mark"); n != 0 {
		t.Errorf("got %d sessions after the change, want 0", n)
	}
	if n := count(t, db, sessions, "other"); n != 2 {
		t.Errorf("got %d sessions of the other account, want 2", n)
	}
}

func TestSetPasswordChangesNothingWhenTheSessionsStay(t *testing.T) {
	db := newDB(t)
	create(t, db, "mark")
	// Without this table the DELETE fails, after the UPDATE has worked.
	if _, err := db.Exec(t.Context(), `DROP TABLE sessions`); err != nil {
		t.Fatal(err)
	}

	if err := SetPassword(t.Context(), db, "mark", newPassword); err == nil {
		t.Error("got no error")
	}
	if !passwordIs(t, db, "mark", oldPassword) {
		t.Error("the password changed although the sessions were not deleted")
	}
}

func TestSetPasswordNeedsAnAccount(t *testing.T) {
	db := newDB(t)
	if err := SetPassword(t.Context(), db, "nobody", newPassword); !errors.Is(err, ErrNotFound) {
		t.Errorf("got error %v, want ErrNotFound", err)
	}
	if n := count(t, db, `SELECT count(*) FROM users`); n != 0 {
		t.Errorf("got %d accounts, want 0", n)
	}
}

func TestPasswordLength(t *testing.T) {
	tests := []struct {
		name, password string
		want           error
	}{
		{"14 characters", strings.Repeat("a", 14), ErrPasswordTooShort},
		{"15 characters", strings.Repeat("a", 15), nil},
		{"14 Chinese characters are 42 bytes", strings.Repeat("密", 14), ErrPasswordTooShort},
		{"24 Chinese characters are 72 bytes", strings.Repeat("密", 24), nil},
		{"72 bytes", strings.Repeat("a", 72), nil},
		{"73 bytes", strings.Repeat("a", 73), ErrPasswordTooLong},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := hashPassword(tt.password); !errors.Is(err, tt.want) {
				t.Errorf("got error %v, want %v", err, tt.want)
			}
		})
	}
}

// No database here: a refused name or password must stop before it is used, and
// using the nil pool would panic.
func TestRefusedInputNeverReachesTheDatabase(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"", "two words", "tab\t", "line\n", "bad\xff", strings.Repeat("a", 65)} {
		if err := Create(ctx, nil, name, oldPassword); !errors.Is(err, ErrBadName) {
			t.Errorf("name %q: got error %v, want ErrBadName", name, err)
		}
	}
	if err := Create(ctx, nil, "mark", "short"); !errors.Is(err, ErrPasswordTooShort) {
		t.Errorf("create: got error %v, want ErrPasswordTooShort", err)
	}
	if err := SetPassword(ctx, nil, "mark", "short"); !errors.Is(err, ErrPasswordTooShort) {
		t.Errorf("set password: got error %v, want ErrPasswordTooShort", err)
	}
}

func TestLongestNameIsCountedInCharacters(t *testing.T) {
	if err := checkName(strings.Repeat("名", 64)); err != nil {
		t.Errorf("64 Chinese characters: %v", err)
	}
}
