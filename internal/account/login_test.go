package account

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

const wrongPassword = "this is the wrong one"

func newLogins(t *testing.T, db *pgxpool.Pool) *Logins {
	t.Helper()
	l, err := NewLogins(db)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func wantWrongLogin(t *testing.T, l *Logins, name, password string) {
	t.Helper()
	if _, err := l.Login(t.Context(), name, password); !errors.Is(err, ErrWrongLogin) {
		t.Fatalf("got error %v, want ErrWrongLogin", err)
	}
}

func TestLoginStartsASessionForTheRightAccount(t *testing.T) {
	db := newDB(t)
	create(t, db, "other")
	create(t, db, "mark")
	l := newLogins(t, db)

	token, err := l.Login(t.Context(), "mark", oldPassword)
	if err != nil {
		t.Fatal(err)
	}

	user, err := SessionUser(t.Context(), db, token)
	if err != nil {
		t.Fatal(err)
	}
	if want := count(t, db, `SELECT id FROM users WHERE login_name = 'mark'`); user != int64(want) {
		t.Errorf("the session belongs to account %d, want %d", user, want)
	}
	if n := count(t, db, `SELECT count(*) FROM sessions WHERE sessions::text LIKE '%' || $1 || '%'`, token); n != 0 {
		t.Error("the token itself is stored")
	}
	if n := count(t, db, `SELECT count(*) FROM sessions WHERE expires_at = created_at + interval '168 hours'`); n != 1 {
		t.Error("the session does not last 7 days")
	}
}

func TestFifthFailureBlocksEveryNameTheSame(t *testing.T) {
	db := newDB(t)
	create(t, db, "mark")
	l := newLogins(t, db)
	now := time.Now()
	l.now = func() time.Time { return now }
	calculations := 0
	l.compare = func(hash, password []byte) error {
		calculations++
		return bcrypt.CompareHashAndPassword(hash, password)
	}

	// A difference between the two would show which names have an account.
	for _, name := range []string{"mark", "nobody"} {
		calculations = 0
		for range 5 {
			wantWrongLogin(t, l, name, wrongPassword)
		}
		var tooMany *TooManyAttemptsError
		if _, err := l.Login(t.Context(), name, oldPassword); !errors.As(err, &tooMany) || tooMany.RetryAfter != 15*time.Minute {
			t.Errorf("%s: got error %v after 5 failures, want a wait of 15 minutes", name, err)
		}
		if calculations != 5 {
			t.Errorf("%s: bcrypt ran %d times, want 5", name, calculations)
		}
	}

	now = now.Add(15 * time.Minute)
	if _, err := l.Login(t.Context(), "mark", oldPassword); err != nil {
		t.Errorf("after 15 minutes: %v", err)
	}
}

func TestDummyHashIsAsSlowAsARealOne(t *testing.T) {
	l := newLogins(t, nil)
	if cost, err := bcrypt.Cost(l.dummyHash); err != nil || cost != bcryptCost {
		t.Errorf("got cost %d and error %v, want %d", cost, err, bcryptCost)
	}
}

func TestSimultaneousLoginsCannotPassTheLimits(t *testing.T) {
	db := newDB(t)
	create(t, db, "mark")
	l := newLogins(t, db)
	var running, calculations atomic.Int32
	l.compare = func(hash, password []byte) error {
		if running.Add(1) > 1 {
			t.Error("two bcrypt calculations ran at the same time")
		}
		defer running.Add(-1)
		calculations.Add(1)
		time.Sleep(5 * time.Millisecond) // gives the others time to get in
		return bcrypt.CompareHashAndPassword(hash, password)
	}

	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			var tooMany *TooManyAttemptsError
			if _, err := l.Login(t.Context(), "mark", wrongPassword); !errors.Is(err, ErrWrongLogin) && !errors.As(err, &tooMany) {
				t.Errorf("got error %v", err)
			}
		})
	}
	wg.Wait()
	if n := calculations.Load(); n != 5 {
		t.Errorf("got %d guesses, want 5", n)
	}
}

func TestLoginGivesUpWaitingForBcrypt(t *testing.T) {
	db := newDB(t)
	create(t, db, "mark")
	l := newLogins(t, db)
	l.maxWait = 10 * time.Millisecond
	l.bcryptSlot <- struct{}{} // another login is calculating

	var tooMany *TooManyAttemptsError
	if _, err := l.Login(t.Context(), "mark", oldPassword); !errors.As(err, &tooMany) {
		t.Errorf("got error %v, want a TooManyAttemptsError", err)
	}

	<-l.bcryptSlot
	if _, err := l.Login(t.Context(), "mark", oldPassword); err != nil {
		t.Errorf("after the other login: %v", err)
	}
}

func TestPasswordLongerThanBcryptReadsIsWrong(t *testing.T) {
	db := newDB(t)
	longest := "123456789 123456789 123456789 123456789 123456789 123456789 123456789 12"
	if err := Create(t.Context(), db, "mark", longest); err != nil {
		t.Fatal(err)
	}
	l := newLogins(t, db)
	wantWrongLogin(t, l, "mark", longest+"3")
	if _, err := l.Login(t.Context(), "mark", longest); err != nil {
		t.Error(err)
	}
}

func TestPasswordChangedDuringALoginLeavesNoSession(t *testing.T) {
	db := newDB(t)
	create(t, db, "mark")

	t.Run("change ends before the session starts", func(t *testing.T) {
		l := newLogins(t, db)
		l.compare = func(hash, password []byte) error {
			err := bcrypt.CompareHashAndPassword(hash, password)
			if err := SetPassword(t.Context(), db, "mark", newPassword); err != nil {
				t.Error(err)
			}
			return err
		}
		wantWrongLogin(t, l, "mark", oldPassword)
	})

	t.Run("change is running when the session starts", func(t *testing.T) {
		l := newLogins(t, db)
		// The steps of SetPassword, one by one.
		tx, err := db.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background()) //nolint:errcheck // does nothing after the commit
		if _, err := tx.Exec(t.Context(), `UPDATE users SET password_hash = 'changed'`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), `DELETE FROM sessions`); err != nil {
			t.Fatal(err)
		}

		login := make(chan error, 1)
		go func() {
			_, err := l.Login(t.Context(), "mark", newPassword) // still the old hash here
			login <- err
		}()
		waiting := func() bool {
			return count(t, db, `SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%INSERT INTO sessions%'`) == 1
		}
		for !waiting() {
			select {
			case err := <-login:
				t.Fatalf("the login did not wait for the password change, and returned %v", err)
			case <-time.After(5 * time.Millisecond):
			}
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-login; !errors.Is(err, ErrWrongLogin) {
			t.Errorf("got error %v, want ErrWrongLogin", err)
		}
	})

	if n := count(t, db, `SELECT count(*) FROM sessions`); n != 0 {
		t.Errorf("got %d sessions, want 0", n)
	}
}

func TestExpiredSessions(t *testing.T) {
	db := newDB(t)
	create(t, db, "mark")
	l := newLogins(t, db)
	var tokens [2]string
	for i := range tokens {
		var err error
		if tokens[i], err = l.Login(t.Context(), "mark", oldPassword); err != nil {
			t.Fatal(err)
		}
	}
	expired, valid := tokens[0], tokens[1]
	if _, err := db.Exec(t.Context(), `UPDATE sessions SET expires_at = now() WHERE token_hash = $1`, hashToken(expired)); err != nil {
		t.Fatal(err)
	}

	// Refused although it is still in the table.
	if _, err := SessionUser(t.Context(), db, expired); !errors.Is(err, ErrNoSession) {
		t.Errorf("expired session: got error %v, want ErrNoSession", err)
	}
	if n, err := DeleteExpiredSessions(t.Context(), db); n != 1 || err != nil {
		t.Errorf("deleted %d sessions with error %v, want 1", n, err)
	}
	if _, err := SessionUser(t.Context(), db, valid); err != nil {
		t.Errorf("valid session: %v", err)
	}
}

func TestSuccessfulLoginForgetsTheFailures(t *testing.T) {
	db := newDB(t)
	create(t, db, "mark")
	l := newLogins(t, db)
	for range 2 {
		for range 4 {
			wantWrongLogin(t, l, "mark", wrongPassword)
		}
		if _, err := l.Login(t.Context(), "mark", oldPassword); err != nil {
			t.Fatal(err)
		}
	}
}

// The password of the dummy hash is in the public source code.
func TestPasswordOfTheDummyHashIsAFailureToo(t *testing.T) {
	l := newLogins(t, newDB(t))
	for range 5 {
		wantWrongLogin(t, l, "nobody", "no account has this hash")
	}
	var tooMany *TooManyAttemptsError
	if _, err := l.Login(t.Context(), "nobody", wrongPassword); !errors.As(err, &tooMany) {
		t.Errorf("got error %v, want a TooManyAttemptsError", err)
	}
}
