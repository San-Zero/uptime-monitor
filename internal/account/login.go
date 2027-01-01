package account

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

// maxBcryptWait is how long a login waits for the others before it.
const maxBcryptWait = 3 * time.Second

// ErrWrongLogin does not say whether the name or the password is wrong.
var ErrWrongLogin = errors.New("wrong login name or password")

// TooManyAttemptsError says when the next attempt makes sense.
type TooManyAttemptsError struct {
	RetryAfter time.Duration
}

func (e *TooManyAttemptsError) Error() string {
	return fmt.Sprintf("too many login attempts, retry after %s", e.RetryAfter)
}

// Logins checks passwords and starts sessions. A program needs exactly one: the
// failure counts and the limit on bcrypt are inside it.
type Logins struct {
	db       *pgxpool.Pool
	attempts attempts
	// bcryptSlot holds at most one value, and whoever put it in may run bcrypt.
	// Without this limit, many logins could take the CPU away from the checks.
	bcryptSlot chan struct{}
	// dummyHash is compared when there is no account, so that the answer takes
	// as long as for a wrong password.
	dummyHash []byte

	// Tests replace these.
	now     func() time.Time
	compare func(hash, password []byte) error
	maxWait time.Duration
}

func NewLogins(db *pgxpool.Pool) (*Logins, error) {
	dummyHash, err := bcrypt.GenerateFromPassword([]byte("no account has this hash"), bcryptCost)
	if err != nil {
		return nil, fmt.Errorf("make the dummy hash: %w", err)
	}
	return &Logins{
		db:         db,
		attempts:   attempts{byName: map[string]failures{}},
		bcryptSlot: make(chan struct{}, 1),
		dummyHash:  dummyHash,
		now:        time.Now,
		compare:    bcrypt.CompareHashAndPassword,
		maxWait:    maxBcryptWait,
	}, nil
}

// Login returns the token of a new session. It fails with ErrBadName,
// ErrWrongLogin or a *TooManyAttemptsError; any other error is a fault of ours.
func (l *Logins) Login(ctx context.Context, name, password string) (token string, err error) {
	// No account can have such a name, and checking it here keeps it out of the
	// counts and the database.
	if err := checkName(name); err != nil {
		return "", err
	}
	userID, hash, err := l.checkPassword(ctx, name, password)
	if err != nil {
		return "", err
	}
	return startSession(ctx, l.db, userID, hash)
}

// checkPassword returns the account and the hash that the password matched.
//
// The account is read before the wait for bcrypt: with the slot taken, one
// query that hangs would make every other login a "too many attempts".
func (l *Logins) checkPassword(ctx context.Context, name, password string) (userID int64, hash string, err error) {
	// A blocked name is refused before the query and the wait for the slot.
	if wait := l.attempts.blockedFor(name, l.now()); wait > 0 {
		return 0, "", &TooManyAttemptsError{wait}
	}

	err = l.db.QueryRow(ctx, `SELECT id, password_hash FROM users WHERE login_name = $1`, name).Scan(&userID, &hash)
	exists := !errors.Is(err, pgx.ErrNoRows)
	if exists && err != nil {
		return 0, "", fmt.Errorf("find the account: %w", err)
	}

	if err := l.takeBcryptSlot(ctx); err != nil {
		return 0, "", err
	}
	defer func() { <-l.bcryptSlot }()

	// Check again: others may have failed with this name during the wait. Only
	// one login at a time gets here, so the count cannot change before fail.
	if wait := l.attempts.blockedFor(name, l.now()); wait > 0 {
		return 0, "", &TooManyAttemptsError{wait}
	}

	compared := []byte(hash)
	if !exists {
		compared = l.dummyHash
	}

	err = l.compare(compared, []byte(password))
	if err != nil && !errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
		return 0, "", fmt.Errorf("compare the password: %w", err)
	}
	// bcrypt ignores everything after maxPasswordBytes when it compares.
	if err != nil || !exists || len(password) > maxPasswordBytes {
		l.attempts.fail(name, l.now())
		return 0, "", ErrWrongLogin
	}
	l.attempts.succeed(name)
	return userID, hash, nil
}

// takeBcryptSlot waits until the caller may run bcrypt. When it returns nil,
// the caller has to empty the slot again.
func (l *Logins) takeBcryptSlot(ctx context.Context) error {
	// select continues with the first case that is possible.
	select {
	case l.bcryptSlot <- struct{}{}:
		return nil
	case <-time.After(l.maxWait):
		return &TooManyAttemptsError{l.maxWait}
	case <-ctx.Done():
		// The time limit of the request ended during the wait. That is also a
		// busy slot, not a fault of ours. Otherwise the client has left.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return &TooManyAttemptsError{l.maxWait}
		}
		return ctx.Err()
	}
}
