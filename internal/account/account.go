// Package account creates the accounts and changes their passwords. The login
// itself is not here.
package account

import (
	"context"
	"errors"
	"fmt"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const maxNameChars = 64

var (
	ErrNameTaken = errors.New("this login name already exists")
	ErrNotFound  = errors.New("no account has this login name")
	ErrBadName   = fmt.Errorf("the login name needs 1 to %d visible characters, without spaces", maxNameChars)
)

// Create adds an account. When the name exists, that account does not change.
func Create(ctx context.Context, db *pgxpool.Pool, name, password string) error {
	if err := checkName(name); err != nil {
		return err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}

	_, err = db.Exec(ctx, `INSERT INTO users (login_name, password_hash, created_at) VALUES ($1, $2, now())`, name, hash)
	// The unique constraint decides, not a query before the INSERT: two commands
	// at the same time could both find the name free.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation
		return ErrNameTaken
	}
	if err != nil {
		return fmt.Errorf("add the account: %w", err)
	}
	return nil
}

// SetPassword replaces the password and logs the account out everywhere: whoever
// knew the old password may still have a session.
func SetPassword(ctx context.Context, db *pgxpool.Pool, name, password string) error {
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}

	// One transaction: a new password that leaves the old sessions alive would
	// look like a success.
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var userID int64
		err := tx.QueryRow(ctx, `UPDATE users SET password_hash = $1 WHERE login_name = $2 RETURNING id`, hash, name).Scan(&userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID)
		return err
	})
	if err != nil {
		return fmt.Errorf("change the password: %w", err)
	}
	return nil
}

func checkName(name string) error {
	if n := utf8.RuneCountInString(name); n < 1 || n > maxNameChars || !utf8.ValidString(name) {
		return ErrBadName
	}
	for _, r := range name {
		if !unicode.IsGraphic(r) || unicode.IsSpace(r) {
			return ErrBadName
		}
	}
	return nil
}
