package queue

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/San-Zero/uptime-monitor/internal/database/dbtest"
)

// long keeps a message hidden until the end of a test.
const long = 10 * time.Minute

var site7 = Check{SiteID: 7, ScheduledAt: time.Date(2027, 1, 1, 10, 0, 0, 123456000, time.UTC)}

func newDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	db, err := pgxpool.New(t.Context(), dbtest.Migrated(t).String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

func begin(t *testing.T, db *pgxpool.Pool) pgx.Tx {
	t.Helper()
	tx, err := db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// A test that fails halfway leaves the transaction open, and db.Close would
	// wait for it forever. After a commit or a rollback this does nothing.
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

func commit(t *testing.T, tx pgx.Tx) {
	t.Helper()
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func rollback(t *testing.T, tx pgx.Tx) {
	t.Helper()
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// send adds a message and commits.
func send[T any](t *testing.T, db *pgxpool.Pool, q Queue[T], body T) {
	t.Helper()
	tx := begin(t, db)
	if err := q.Send(t.Context(), tx, body); err != nil {
		t.Fatal(err)
	}
	commit(t, tx)
}

// take expects a message.
func take[T any](t *testing.T, q Queue[T], hide time.Duration) Message[T] {
	t.Helper()
	msg, ok, err := q.Receive(t.Context(), hide)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("got no message, want one")
	}
	return msg
}

// takeAgain waits until a hidden message appears again.
func takeAgain[T any](t *testing.T, q Queue[T], hide time.Duration) Message[T] {
	t.Helper()
	for range 100 {
		msg, ok, err := q.Receive(t.Context(), hide)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			return msg
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the message did not appear again")
	panic("unreachable")
}

// wantNone expects that no message is available.
func wantNone[T any](t *testing.T, q Queue[T]) {
	t.Helper()
	msg, ok, err := q.Receive(t.Context(), long)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatalf("got message %+v, want none", msg)
	}
}

func remove[T any](t *testing.T, q Queue[T], tx pgx.Tx, id MessageID[T]) (deleted bool) {
	t.Helper()
	deleted, err := q.Delete(t.Context(), tx, id)
	if err != nil {
		t.Fatal(err)
	}
	return deleted
}

// stored returns the IDs of all messages in a table of PGMQ, hidden or not.
func stored[T any](t *testing.T, db *pgxpool.Pool, table string) []MessageID[T] {
	t.Helper()
	rows, err := db.Query(t.Context(), `SELECT msg_id FROM pgmq.`+table+` ORDER BY msg_id`)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[MessageID[T]])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestSendFollowsTheTransaction(t *testing.T) {
	db := newDB(t)
	q := NewChecks(db)
	wantNone(t, q) // an empty queue is not an error

	tx := begin(t, db)
	if err := q.Send(t.Context(), tx, site7); err != nil {
		t.Fatal(err)
	}
	wantNone(t, q) // not committed yet
	rollback(t, tx)
	wantNone(t, q)

	send(t, db, q, site7)
	msg := take(t, q, long)
	// Equal and not ==, which also compares the time zone pointers.
	if msg.Body.SiteID != site7.SiteID || !msg.Body.ScheduledAt.Equal(site7.ScheduledAt) {
		t.Errorf("got %+v, want %+v", msg.Body, site7)
	}
}

func TestDeleteFollowsTheTransaction(t *testing.T) {
	db := newDB(t)
	q := NewChecks(db)
	send(t, db, q, site7)

	first := take(t, q, time.Second)
	tx := begin(t, db)
	if !remove(t, q, tx, first.ID) {
		t.Error("the message was there, but Delete says it was gone")
	}
	rollback(t, tx)

	again := takeAgain(t, q, time.Second)
	if again.ID != first.ID {
		t.Errorf("got message %d, want %d", again.ID, first.ID)
	}
	if first.Reads != 1 || again.Reads != 2 {
		t.Errorf("got %d and %d reads, want 1 and 2", first.Reads, again.Reads)
	}

	tx = begin(t, db)
	remove(t, q, tx, again.ID)
	commit(t, tx)
	time.Sleep(1100 * time.Millisecond) // until it would appear again
	wantNone(t, q)

	tx = begin(t, db)
	if remove(t, q, tx, again.ID) {
		t.Error("the message was gone, but Delete says it was there")
	}
	rollback(t, tx)
}

func TestOtherMessagesStay(t *testing.T) {
	db := newDB(t)
	q := NewChecks(db)
	var taken []Message[Check]
	for _, site := range []int64{7, 8, 9} {
		send(t, db, q, Check{SiteID: site, ScheduledAt: site7.ScheduledAt})
	}
	// Taking a message must not hide the ones that nobody took yet.
	for _, site := range []int64{7, 8, 9} {
		msg := take(t, q, long)
		if msg.Body.SiteID != site {
			t.Errorf("got site %d, want %d", msg.Body.SiteID, site)
		}
		taken = append(taken, msg)
	}
	wantNone(t, q) // and the ones that were taken stay hidden

	// The middle one, so that deleting an older or a newer one shows as well.
	tx := begin(t, db)
	remove(t, q, tx, taken[1].ID)
	commit(t, tx)
	if got, want := stored[Check](t, db, "q_checks"), []MessageID[Check]{taken[0].ID, taken[2].ID}; !slices.Equal(got, want) {
		t.Errorf("messages %v are left, want %v", got, want)
	}
	wantNone(t, q)

	// PGMQ can also move a message to an archive, which would grow forever.
	if got := stored[Check](t, db, "a_checks"); len(got) != 0 {
		t.Errorf("messages %v are in the archive, want none", got)
	}
}

func TestReceiveHidesTheMessage(t *testing.T) {
	db := newDB(t)
	q := NewChecks(db)
	send(t, db, q, site7)

	// A wrong time must not take the message.
	for _, hide := range []time.Duration{-time.Second, 0, 500 * time.Millisecond, 1500 * time.Millisecond} {
		if _, _, err := q.Receive(t.Context(), hide); err == nil {
			t.Errorf("hiding for %v returned no error", hide)
		}
	}

	if msg := take(t, q, 30*time.Second); msg.Reads != 1 {
		t.Errorf("got %d reads, want 1", msg.Reads)
	}
	wantNone(t, q)

	// The seconds arrive as seconds.
	var left float64
	if err := db.QueryRow(t.Context(), `SELECT extract(epoch FROM vt - last_read_at)::float8 FROM pgmq.q_checks`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left < 29.9 || left > 30.1 {
		t.Errorf("hidden for %v seconds, want 30", left)
	}
}

func TestQueuesAreSeparate(t *testing.T) {
	db := newDB(t)
	checks, notifications := NewChecks(db), NewNotifications(db)

	send(t, db, checks, site7)
	wantNone(t, notifications)
	send(t, db, notifications, Notification{NotificationID: 3})
	msg := take(t, notifications, long)
	if msg.Body.NotificationID != 3 {
		t.Errorf("got %+v, want notification 3", msg.Body)
	}
	if msg := take(t, checks, long); msg.Body.SiteID != 7 {
		t.Errorf("got %+v, want site 7", msg.Body)
	}

	// Both messages have the ID 1, so deleting in the wrong queue would work.
	tx := begin(t, db)
	remove(t, notifications, tx, msg.ID)
	commit(t, tx)
	if got := stored[Notification](t, db, "q_notifications"); len(got) != 0 {
		t.Errorf("notifications %v are left, want none", got)
	}
	if got := stored[Check](t, db, "q_checks"); len(got) != 1 {
		t.Errorf("checks %v are left, want one", got)
	}
}

func TestIncompleteMessages(t *testing.T) {
	db := newDB(t)
	checks, notifications := NewChecks(db), NewNotifications(db)

	tx := begin(t, db)
	for _, c := range []Check{{SiteID: 7}, {ScheduledAt: site7.ScheduledAt}} {
		if err := checks.Send(t.Context(), tx, c); err == nil {
			t.Errorf("sending %+v returned no error", c)
		}
	}
	if err := notifications.Send(t.Context(), tx, Notification{}); err == nil {
		t.Error("sending an empty notification returned no error")
	}
	rollback(t, tx)

	// Messages that did not come from Send. NULL has no content at all.
	for _, content := range []string{`'"text"'`, `'{}'`, `'{"site_id": 7}'`, `'{"site_id": 7, "scheduled_at": "soon"}'`, `NULL`} {
		var id int64
		if err := db.QueryRow(t.Context(), `SELECT pgmq.send('checks', `+content+`::jsonb)`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		_, ok, err := checks.Receive(t.Context(), long)
		var unreadable *UnreadableError
		if ok || !errors.As(err, &unreadable) {
			t.Errorf("%s: got ok %v and error %v, want an UnreadableError", content, ok, err)
			continue
		}
		if unreadable.ID != id || unreadable.Reads != 1 {
			t.Errorf("%s: got message %d with %d reads, want %d with 1", content, unreadable.ID, unreadable.Reads, id)
		}
	}
}
