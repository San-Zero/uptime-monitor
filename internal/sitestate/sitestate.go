// Package sitestate decides when a site goes down and when it recovers. It
// holds the rules of docs/adr/0003-down-detection.md and uses neither the
// database nor the network.
package sitestate

import (
	"fmt"
	"time"
)

// failuresUntilDown is how many failures in a row mean that a site is down.
const failuresUntilDown = 2

// Status is what is known about a site.
type Status string

const (
	Pending Status = "pending" // no check has settled it yet
	Up      Status = "up"
	Down    Status = "down"
)

// Outcome is what one check found.
type Outcome string

const (
	Success Outcome = "success"
	Failure Outcome = "failure"
	Unknown Outcome = "unknown" // our own network was down
)

// State is what the rules remember about a site between two checks.
type State struct {
	Status              Status
	ConsecutiveFailures int
	// FirstFailedAt is when the current run of failures began. It is zero
	// when the last known result was a success.
	FirstFailedAt time.Time
	// LastCheckedAt is the start of the newest check that was a success or a
	// failure. It is zero when there has been none.
	LastCheckedAt time.Time
}

// Result is the result of one check.
type Result struct {
	Outcome   Outcome
	CheckedAt time.Time // when the check started
	Cause     string    // why it failed, for example "404" or "timeout"
}

// EventKind says what a result changed for the people watching the site.
type EventKind string

const (
	NoEvent   EventKind = "" // the zero value: nothing to report
	WentDown  EventKind = "down"
	Recovered EventKind = "recovered"
)

// Event is what a result changed. Cause is set only when Kind is WentDown.
type Event struct {
	Kind  EventKind
	Cause string
}

// Apply returns the state after result, and the event that result caused.
// The caller must apply the results of one site one at a time.
func Apply(state State, result Result) (State, Event, error) {
	switch result.Outcome {
	case Success, Failure:
	case Unknown:
		// It says nothing about the site, so it does not make other results
		// old either: LastCheckedAt stays as it was.
		return state, Event{}, nil
	default:
		return state, Event{}, fmt.Errorf("unexpected outcome %q", result.Outcome)
	}

	if result.CheckedAt.Before(state.LastCheckedAt) {
		return state, Event{}, nil
	}
	state.LastCheckedAt = result.CheckedAt

	if result.Outcome == Success {
		wasDown := state.Status == Down
		state.Status = Up
		state.ConsecutiveFailures = 0
		state.FirstFailedAt = time.Time{}
		if wasDown {
			return state, Event{Kind: Recovered}, nil
		}
		return state, Event{}, nil
	}

	if state.ConsecutiveFailures == 0 {
		state.FirstFailedAt = result.CheckedAt
	}
	state.ConsecutiveFailures++
	if state.Status != Down && state.ConsecutiveFailures >= failuresUntilDown {
		state.Status = Down
		return state, Event{Kind: WentDown, Cause: result.Cause}, nil
	}
	return state, Event{}, nil
}
