package account

import (
	"sync"
	"time"
)

const (
	maxFailures   = 5
	failureWindow = 15 * time.Minute
)

// attempts counts the failed logins of every login name, also of names without
// an account: otherwise a block would show that the account exists.
//
// It is only kept in memory. A restart forgets it, which gives an attacker at
// most maxFailures more guesses for each name.
type attempts struct {
	mu     sync.Mutex // requests run at the same time, and a map does not allow that
	byName map[string]failures
}

// failures is one window: it starts with the first failure and does not move.
type failures struct {
	count int
	first time.Time
}

// blockedFor returns how long the name still has to wait, or 0.
func (a *attempts) blockedFor(name string, now time.Time) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.byName[name] // the zero value when the name is not there
	if f.count < maxFailures {
		return 0
	}
	return max(0, f.first.Add(failureWindow).Sub(now))
}

func (a *attempts) fail(name string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// Forget every window that is over, this name's too, so that made-up names
	// do not fill the memory.
	for n, f := range a.byName {
		if now.Sub(f.first) >= failureWindow {
			delete(a.byName, n)
		}
	}
	f := a.byName[name]
	if f.count == 0 {
		f.first = now
	}
	f.count++
	a.byName[name] = f // f is a copy, so it has to be stored again
}

func (a *attempts) succeed(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.byName, name)
}
