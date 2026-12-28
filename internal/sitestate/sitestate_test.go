package sitestate

import (
	"testing"
	"time"
)

// at returns a time that many minutes after 10:00.
func at(minute int) time.Time {
	return time.Date(2026, 12, 28, 10, minute, 0, 0, time.UTC)
}

func success(minute int) Result {
	return Result{Outcome: Success, CheckedAt: at(minute)}
}

func failure(minute int, cause string) Result {
	return Result{Outcome: Failure, CheckedAt: at(minute), Cause: cause}
}

func unknown(minute int) Result {
	return Result{Outcome: Unknown, CheckedAt: at(minute)}
}

func TestApply(t *testing.T) {
	// A step is one result, in the order in which the results are written,
	// and what must be true after it.
	type step struct {
		result Result
		state  State
		event  Event
	}

	up := State{Status: Up, LastCheckedAt: at(0)}
	down := State{Status: Down, ConsecutiveFailures: 2, FirstFailedAt: at(4), LastCheckedAt: at(5)}

	// The numbers are those of the list the owner agreed on.
	tests := []struct {
		name  string
		start State
		steps []step
	}{
		{"1 up, two failures", up, []step{
			{failure(1, "timeout"), State{Up, 1, at(1), at(1)}, Event{}},
			{failure(2, "timeout"), State{Down, 2, at(1), at(2)}, Event{WentDown, "timeout"}},
		}},
		{"2 pending, two failures", State{Status: Pending}, []step{
			{failure(0, "dns"), State{Pending, 1, at(0), at(0)}, Event{}},
			{failure(1, "dns"), State{Down, 2, at(0), at(1)}, Event{WentDown, "dns"}},
		}},
		{"3 pending, success", State{Status: Pending}, []step{
			{success(0), State{Status: Up, LastCheckedAt: at(0)}, Event{}},
		}},
		{"4 the cause is that of the deciding failure", up, []step{
			{failure(1, "timeout"), State{Up, 1, at(1), at(1)}, Event{}},
			{failure(2, "404"), State{Down, 2, at(1), at(2)}, Event{WentDown, "404"}},
		}},
		{"5 down, another failure", down, []step{
			{failure(6, "timeout"), State{Down, 3, at(4), at(6)}, Event{}},
		}},
		{"6 an unknown does not make a late failure old", up, []step{
			{failure(1, "timeout"), State{Up, 1, at(1), at(1)}, Event{}},
			{unknown(3), State{Up, 1, at(1), at(1)}, Event{}},
			{failure(2, "timeout"), State{Down, 2, at(1), at(2)}, Event{WentDown, "timeout"}},
		}},
		{"7 up, unknown", up, []step{
			{unknown(1), up, Event{}},
		}},
		{"8 down, success", down, []step{
			{success(6), State{Status: Up, LastCheckedAt: at(6)}, Event{Kind: Recovered}},
		}},
		{"9 a success starts the count again", up, []step{
			{failure(1, "timeout"), State{Up, 1, at(1), at(1)}, Event{}},
			{success(2), State{Status: Up, LastCheckedAt: at(2)}, Event{}},
			{failure(3, "timeout"), State{Up, 1, at(3), at(3)}, Event{}},
		}},
		{"10 an unknown does not break the run of failures", up, []step{
			{failure(1, "timeout"), State{Up, 1, at(1), at(1)}, Event{}},
			{unknown(2), State{Up, 1, at(1), at(1)}, Event{}},
			{failure(3, "timeout"), State{Down, 2, at(1), at(3)}, Event{WentDown, "timeout"}},
		}},
		{"11 down, a late success is old", down, []step{
			{success(4), down, Event{}},
		}},
		// Added by Claude.
		{"12 pending, unknown", State{Status: Pending}, []step{
			{unknown(0), State{Status: Pending}, Event{}},
		}},
		{"13 down, unknown", down, []step{
			{unknown(6), down, Event{}},
		}},
		{"14 up, a late failure is old", State{Status: Up, LastCheckedAt: at(2)}, []step{
			{failure(1, "timeout"), State{Status: Up, LastCheckedAt: at(2)}, Event{}},
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := tt.start
			for i, step := range tt.steps {
				var event Event
				var err error
				state, event, err = Apply(state, step.result)
				if err != nil {
					t.Fatalf("result %d: %v", i+1, err)
				}
				if state != step.state {
					t.Errorf("result %d: got state %+v, want %+v", i+1, state, step.state)
				}
				if event != step.event {
					t.Errorf("result %d: got event %+v, want %+v", i+1, event, step.event)
				}
			}
		})
	}
}

// Added by Claude: a mistake in the caller must not pass as a quiet "no event".
func TestApplyRejectsAnUnexpectedOutcome(t *testing.T) {
	start := State{Status: Up, LastCheckedAt: at(0)}
	state, event, err := Apply(start, Result{CheckedAt: at(1)})
	if err == nil {
		t.Error("got no error, want one")
	}
	if state != start || event != (Event{}) {
		t.Errorf("got state %+v and event %+v, want no change", state, event)
	}
}
