package account

import (
	"testing"
	"time"
)

func TestAttempts(t *testing.T) {
	start := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	a := attempts{byName: map[string]failures{}}
	want := func(name string, now time.Time, want time.Duration) {
		t.Helper() // reports the line of the caller
		if got := a.blockedFor(name, now); got != want {
			t.Errorf("%s is blocked for %v, want %v", name, got, want)
		}
	}

	// Failures at 0, 1, 2, 3 and 4 minutes.
	for minute := range 5 {
		want("mark", at(minute), 0)
		a.fail("mark", at(minute))
	}
	want("mark", at(4), 11*time.Minute) // 15 minutes from the first failure
	want("other", at(4), 0)
	want("mark", at(15).Add(-time.Second), time.Second)
	want("mark", at(15), 0)

	// A new window needs five failures again, and a success ends it early.
	for range 4 {
		a.fail("mark", at(15))
	}
	want("mark", at(15), 0)
	a.succeed("mark")
	a.fail("mark", at(16))
	want("mark", at(16), 0)

	// Windows that are over do not stay in the memory.
	a.fail("other", at(40))
	if len(a.byName) != 1 {
		t.Errorf("got %d names in memory, want only the last one", len(a.byName))
	}
}
