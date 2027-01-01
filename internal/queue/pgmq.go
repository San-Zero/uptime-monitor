package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// NewChecks returns the queue of the checks to run.
func NewChecks(db *pgxpool.Pool) Queue[Check] {
	return &pgmq[Check]{db: db, name: "checks"}
}

// NewNotifications returns the queue of the notifications to send.
func NewNotifications(db *pgxpool.Pool) Queue[Notification] {
	return &pgmq[Notification]{db: db, name: "notifications"}
}

// body is the content of a message. validate finds missing fields, which Go and
// JSON both turn into zero values without an error.
type body interface {
	validate() error
}

// pgmq is a Queue in PostgreSQL. The migrations create the queue itself.
type pgmq[T body] struct {
	db   *pgxpool.Pool // only for Receive, the others use the caller's transaction
	name string
}

func (q *pgmq[T]) Send(ctx context.Context, tx pgx.Tx, body T) error {
	if err := body.validate(); err != nil {
		return fmt.Errorf("send to %s: %w", q.name, err)
	}
	// pgx turns body into JSON.
	if _, err := tx.Exec(ctx, `SELECT pgmq.send($1, $2::jsonb)`, q.name, body); err != nil {
		return fmt.Errorf("send to %s: %w", q.name, err)
	}
	return nil
}

func (q *pgmq[T]) Receive(ctx context.Context, hide time.Duration) (msg Message[T], ok bool, err error) {
	// PGMQ counts in whole seconds. Half a second would become 0, and the
	// message would not be hidden at all.
	if hide < time.Second || hide%time.Second != 0 {
		return Message[T]{}, false, fmt.Errorf("receive from %s: cannot hide a message for %v, use whole seconds", q.name, hide)
	}

	var content []byte
	err = q.db.QueryRow(ctx, `SELECT msg_id, read_ct, message FROM pgmq.read($1, $2, 1)`,
		q.name, int64(hide/time.Second)).Scan(&msg.ID, &msg.Reads, &content)
	if errors.Is(err, pgx.ErrNoRows) {
		return Message[T]{}, false, nil
	}
	if err != nil {
		return Message[T]{}, false, fmt.Errorf("receive from %s: %w", q.name, err)
	}

	err = json.Unmarshal(content, &msg.Body)
	if err == nil {
		err = msg.Body.validate()
	}
	if err != nil {
		return Message[T]{}, false, fmt.Errorf("receive from %s: %w", q.name,
			&UnreadableError{ID: int64(msg.ID), Reads: msg.Reads, Err: err})
	}
	return msg, true, nil
}

func (q *pgmq[T]) Delete(ctx context.Context, tx pgx.Tx, id MessageID[T]) (deleted bool, err error) {
	if err := tx.QueryRow(ctx, `SELECT pgmq.delete($1, $2::bigint)`, q.name, id).Scan(&deleted); err != nil {
		return false, fmt.Errorf("delete message %d from %s: %w", id, q.name, err)
	}
	return deleted, nil
}
