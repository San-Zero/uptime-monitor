package account

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SessionLifetime counts from the login. Using the session does not extend it.
const SessionLifetime = 7 * 24 * time.Hour

// ErrNoSession means that the token is unknown or has expired.
var ErrNoSession = errors.New("no session has this token")

// startSession returns the token of the new session. passwordHash is the one that
// the login checked: if the password has changed since, there is no session.
func startSession(ctx context.Context, db *pgxpool.Pool, userID int64, passwordHash string) (string, error) {
	token := rand.Text() // at least 128 random bits
	// FOR SHARE waits for a SetPassword that is running, and then looks at the
	// new hash. Without it, a login with the old password could add its session
	// just after SetPassword has deleted the others.
	tag, err := db.Exec(ctx, `
		INSERT INTO sessions (token_hash, user_id, created_at, expires_at)
		SELECT $1, id, now(), now() + $2::interval
		FROM users WHERE id = $3 AND password_hash = $4
		FOR SHARE`,
		hashToken(token), SessionLifetime, userID, passwordHash)
	if err != nil {
		return "", fmt.Errorf("start the session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return "", ErrWrongLogin
	}
	return token, nil
}

// SessionUser returns the account that the token belongs to, or ErrNoSession.
func SessionUser(ctx context.Context, db *pgxpool.Pool, token string) (userID int64, err error) {
	// An expired session may still be in the table until the next cleanup.
	err = db.QueryRow(ctx, `SELECT user_id FROM sessions WHERE token_hash = $1 AND expires_at > now()`, hashToken(token)).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNoSession
	}
	if err != nil {
		return 0, fmt.Errorf("find the session: %w", err)
	}
	return userID, nil
}

// EndSession does nothing when there is no such session.
func EndSession(ctx context.Context, db *pgxpool.Pool, token string) error {
	if _, err := db.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, hashToken(token)); err != nil {
		return fmt.Errorf("end the session: %w", err)
	}
	return nil
}

// DeleteExpiredSessions returns how many sessions it deleted.
func DeleteExpiredSessions(ctx context.Context, db *pgxpool.Pool) (int64, error) {
	tag, err := db.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= now()`)
	if err != nil {
		return 0, fmt.Errorf("delete the expired sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}

// hashToken is fast, unlike the hash of a password: nobody can guess a random
// token, however many tries they have.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
