// Package queue hands out the work of the workers: the checks to run and the
// notifications to send. PGMQ stores it in PostgreSQL (ADR 0001).
package queue

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Queue is one queue whose messages contain a T.
//
// Send and Delete need a transaction, so that they take effect together with
// the other changes of the caller, or not at all. Passing a connection or a pool
// does not compile.
type Queue[T any] interface {
	// Send adds a message. Workers see it after the caller commits tx.
	Send(ctx context.Context, tx pgx.Tx, body T) error

	// Receive takes one message and hides it from the other workers for the
	// given time, which must be in whole seconds. ok is false when no message is
	// available; Receive does not wait for one.
	//
	// It takes no transaction, because the message must be hidden at once, and
	// not only when the work is done. A message that is not deleted in time
	// appears again. So does one that was lost on its way here, for example
	// because ctx was cancelled.
	//
	// The error is an *UnreadableError when a message was taken but its content
	// is wrong.
	Receive(ctx context.Context, hide time.Duration) (msg Message[T], ok bool, err error)

	// Delete removes a message. deleted is false when it was already gone. That
	// is normal when the work took longer than the hidden time and another
	// worker finished it first.
	Delete(ctx context.Context, tx pgx.Tx, id MessageID[T]) (deleted bool, err error)
}

// MessageID is the number of a message in the queue whose messages contain a T.
// Sites, notifications and the messages of every queue are all numbered from 1,
// so with a plain int64, Delete could remove the message of another job. Each
// queue has its own type instead, and a wrong number does not compile.
type MessageID[T any] int64

// Message is a message that a worker has taken.
type Message[T any] struct {
	ID    MessageID[T]
	Reads int // how often it was taken, including this time
	Body  T
}

// UnreadableError reports a message whose content is wrong. The message is
// still in the queue and appears again after the hidden time.
type UnreadableError struct {
	ID    int64 // convert it to the MessageID of its queue to delete the message
	Reads int
	Err   error
}

func (e *UnreadableError) Error() string {
	return fmt.Sprintf("message %d, taken %d times, is unreadable: %v", e.ID, e.Reads, e.Err)
}

func (e *UnreadableError) Unwrap() error { return e.Err }

// Check asks for one check of a site.
type Check struct {
	SiteID int64 `json:"site_id"`
	// ScheduledAt does not change when the check is done again, so it shows
	// which results are duplicates.
	ScheduledAt time.Time `json:"scheduled_at"`
}

func (c Check) validate() error {
	if c.SiteID == 0 || c.ScheduledAt.IsZero() {
		return errors.New("site_id or scheduled_at is missing")
	}
	return nil
}

// Notification asks to send one row of the notifications table.
type Notification struct {
	NotificationID int64 `json:"notification_id"`
}

func (n Notification) validate() error {
	if n.NotificationID == 0 {
		return errors.New("notification_id is missing")
	}
	return nil
}
