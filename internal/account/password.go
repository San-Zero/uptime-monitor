package account

import (
	"fmt"
	"testing"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

const (
	minPasswordChars = 15
	// bcrypt cannot use more than this.
	maxPasswordBytes = 72
)

// Each step up makes one calculation, and so one guess, twice as slow. The cost
// is stored in the hash, so changing it does not break old passwords. It is a
// variable only because the tests lower it.
var bcryptCost = 12

// LowerBcryptCostForTests makes the passwords quick to calculate, and so quick
// to guess. It panics outside a test.
func LowerBcryptCostForTests() {
	if !testing.Testing() {
		panic("LowerBcryptCostForTests called outside a test")
	}
	bcryptCost = bcrypt.MinCost
}

var (
	ErrPasswordTooShort = fmt.Errorf("the password needs at least %d characters", minPasswordChars)
	ErrPasswordTooLong  = fmt.Errorf("the password is longer than %d bytes (a Chinese character is 3 bytes)", maxPasswordBytes)
)

func hashPassword(password string) (string, error) {
	// Characters for the minimum and bytes for the maximum: len counts bytes.
	if utf8.RuneCountInString(password) < minPasswordChars {
		return "", ErrPasswordTooShort
	}
	if len(password) > maxPasswordBytes {
		return "", ErrPasswordTooLong
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return "", fmt.Errorf("hash the password: %w", err)
	}
	return string(hash), nil
}
