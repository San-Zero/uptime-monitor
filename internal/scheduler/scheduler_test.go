package scheduler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/San-Zero/uptime-monitor/internal/database"
	"github.com/San-Zero/uptime-monitor/internal/database/dbtest"
	"github.com/San-Zero/uptime-monitor/internal/queue"
)

var errInjected = errors.New("injected failure")

// hookQueue is the real queue with a replaceable Send.
type hookQueue struct {
	queue.Queue[queue.Check]
	send func(ctx context.Context, tx pgx.Tx, c queue.Check) error
}

func (q *hookQueue) Send(ctx context.Context, tx pgx.Tx, c queue.Check) error {
	if q.send != nil {
		return q.send(ctx, tx, c)
	}
	return q.Queue.Send(ctx, tx, c)
}

func newDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	db, err := pgxpool.New(t.Context(), dbtest.Migrated(t).String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	// The retention job of check_results runs right after the migration and locks
	// sites, because of the foreign key. While a test holds sites, the job waits,
	// and every later read of sites waits behind it. This also cancels a job that
	// already waits.
	exec(t, db, `SELECT remove_retention_policy('check_results')`)
	exec(t, db, `INSERT INTO users (login_name, password_hash, created_at) VALUES ('test', 'x', now())`)
	return db
}

// newScheduler also returns its queue, to inject failures, and its log.
func newScheduler(db *pgxpool.Pool) (*Scheduler, *hookQueue, *bytes.Buffer) {
	q := &hookQueue{Queue: queue.NewChecks(db)}
	log := &bytes.Buffer{}
	return New(slog.New(slog.NewTextHandler(log, nil)), db, q), q, log
}

func exec(t *testing.T, db *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// dbTime returns the time of the database plus d.
func dbTime(t *testing.T, db *pgxpool.Pool, d time.Duration) time.Time {
	t.Helper()
	var now time.Time
	if err := db.QueryRow(t.Context(), `SELECT now()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now.Add(d)
}

func addSite(t *testing.T, db *pgxpool.Pool, id int64, nextCheck time.Time) {
	t.Helper()
	exec(t, db, `INSERT INTO sites (id, user_id, name, url, created_at) OVERRIDING SYSTEM VALUE
		SELECT $1, id, 'site', $2, now() FROM users`, id, "https://example.com/"+strconv.FormatInt(id, 10))
	exec(t, db, `INSERT INTO site_states (site_id, status, consecutive_failures, next_check_at)
		VALUES ($1, 'pending', 0, $2)`, id, nextCheck)
}

func wantNextCheck(t *testing.T, db *pgxpool.Pool, id int64, want time.Time) {
	t.Helper()
	var got time.Time
	if err := db.QueryRow(t.Context(), `SELECT next_check_at FROM site_states WHERE site_id = $1`, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if !got.Equal(want) {
		t.Errorf("site %d: next check at %v, want %v", id, got, want)
	}
}

// queued returns all messages, in the order they were sent.
func queued(t *testing.T, db *pgxpool.Pool) []queue.Check {
	t.Helper()
	rows, err := db.Query(t.Context(), `SELECT message FROM pgmq.q_checks ORDER BY msg_id`)
	if err != nil {
		t.Fatal(err)
	}
	checks, err := pgx.CollectRows(rows, pgx.RowTo[queue.Check])
	if err != nil {
		t.Fatal(err)
	}
	return checks
}

func wantQueued(t *testing.T, db *pgxpool.Pool, want ...queue.Check) {
	t.Helper()
	// Equal and not ==, which also compares the time zone pointers.
	same := func(a, b queue.Check) bool { return a.SiteID == b.SiteID && a.ScheduledAt.Equal(b.ScheduledAt) }
	if got := queued(t, db); !slices.EqualFunc(got, want, same) {
		t.Errorf("queued %v, want %v", got, want)
	}
}

// scanOnce does one round of Run.
func scanOnce(t *testing.T, s *Scheduler) {
	t.Helper()
	runOnce(t.Context(), s.logger, s.scan)
}

func errorsIn(log *bytes.Buffer) int {
	return strings.Count(log.String(), "level=ERROR")
}

func warningsIn(log *bytes.Buffer) int {
	return strings.Count(log.String(), "level=WARN")
}

// scanMustEnd is scanOnce for a database that does not answer. Without a time
// limit the scan would wait forever, so the test has its own.
func scanMustEnd(t *testing.T, s *Scheduler) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		runOnce(ctx, s.logger, s.scan)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(4 * dbTimeout):
		t.Fatal("the scan did not end")
	}
}

// lock runs sql in a transaction of its own, which keeps its locks until it ends.
func lock(t *testing.T, db *pgxpool.Pool, sql string) pgx.Tx {
	t.Helper()
	tx, err := db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// This runs before db.Close, which would else wait for the transaction.
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
	return tx
}

func unlock(t *testing.T, tx pgx.Tx) {
	t.Helper()
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// untilLockWait returns when the work that reports to done has ended, with its
// error, or when something in the database waits for a lock.
func untilLockWait(t *testing.T, db *pgxpool.Pool, done <-chan error) (ended bool, err error) {
	t.Helper()
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			return true, err
		case <-time.After(10 * time.Millisecond):
		}
		if err := db.QueryRow(t.Context(), `SELECT EXISTS (SELECT FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	return false, nil
}

// failedSend checks that a site whose Send fails stays due, and that the next
// scan catches up.
func failedSend(t *testing.T, send func(q *hookQueue) func(context.Context, pgx.Tx, queue.Check) error) {
	t.Helper()
	db := newDB(t)
	s, q, log := newScheduler(db)
	due := dbTime(t, db, -3*time.Second)
	addSite(t, db, 7, due)

	q.send = send(q)
	scanOnce(t, s)
	wantNextCheck(t, db, 7, due)
	wantQueued(t, db)
	if errorsIn(log) != 1 {
		t.Errorf("want one error, got log:\n%s", log)
	}

	q.send = nil
	scanOnce(t, s)
	wantNextCheck(t, db, 7, due.Add(time.Minute))
	wantQueued(t, db, queue.Check{SiteID: 7, ScheduledAt: due})
}

// Case 1.
func TestFailureBeforeSendChangesNothing(t *testing.T) {
	failedSend(t, func(*hookQueue) func(context.Context, pgx.Tx, queue.Check) error {
		return func(context.Context, pgx.Tx, queue.Check) error { return errInjected }
	})
}

// Case 2.
func TestSecondSchedulerWithAnOldListSendsNothing(t *testing.T) {
	db := newDB(t)
	first, _, firstLog := newScheduler(db)
	second, _, secondLog := newScheduler(db)
	due := dbTime(t, db, -3*time.Second)
	addSite(t, db, 7, due)

	var lists [][]int64
	for _, s := range []*Scheduler{first, second} {
		ids, err := s.due(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ids, []int64{7}) {
			t.Fatalf("listed %v, want site 7", ids)
		}
		lists = append(lists, ids)
	}
	for i, s := range []*Scheduler{first, second} {
		if err := s.scheduleInBatches(t.Context(), lists[i]); err != nil {
			t.Fatal(err)
		}
	}

	wantQueued(t, db, queue.Check{SiteID: 7, ScheduledAt: due})
	wantNextCheck(t, db, 7, due.Add(time.Minute))
	// A site that is no longer due was not skipped because of a lock.
	if firstLog.Len()+secondLog.Len() != 0 {
		t.Errorf("want an empty log, got:\n%s%s", firstLog, secondLog)
	}
}

// Case 3.
func TestNextCheckCountsFromThePlannedTime(t *testing.T) {
	db := newDB(t)
	s, _, _ := newScheduler(db)
	due := dbTime(t, db, -3*time.Second)
	addSite(t, db, 7, due)

	scanOnce(t, s)

	wantNextCheck(t, db, 7, due.Add(time.Minute))
	wantQueued(t, db, queue.Check{SiteID: 7, ScheduledAt: due})
}

// Case 4.
func TestFailingSiteDoesNotHoldBackTheOthers(t *testing.T) {
	db := newDB(t)
	s, q, log := newScheduler(db)
	due7 := dbTime(t, db, -30*time.Second)
	due8, due9 := due7.Add(time.Second), due7.Add(2*time.Second)
	addSite(t, db, 9, due9)
	addSite(t, db, 7, due7)
	addSite(t, db, 8, due8)
	q.send = func(ctx context.Context, tx pgx.Tx, c queue.Check) error {
		if c.SiteID == 7 {
			return errInjected
		}
		return q.Queue.Send(ctx, tx, c)
	}

	scanOnce(t, s)

	wantQueued(t, db, queue.Check{SiteID: 8, ScheduledAt: due8}, queue.Check{SiteID: 9, ScheduledAt: due9})
	wantNextCheck(t, db, 7, due7)
	if errorsIn(log) != 1 || !strings.Contains(log.String(), "site_id=7 ") {
		t.Errorf("want one error about site 7, got log:\n%s", log)
	}
	if warningsIn(log) != 1 {
		t.Errorf("want one warning about the batch, got log:\n%s", log)
	}
}

// Case 5.
func TestFailureAfterSendChangesNothing(t *testing.T) {
	failedSend(t, func(q *hookQueue) func(context.Context, pgx.Tx, queue.Check) error {
		return func(ctx context.Context, tx pgx.Tx, c queue.Check) error {
			if err := q.Queue.Send(ctx, tx, c); err != nil {
				return err
			}
			return errInjected
		}
	})
}

// Case 6.
func TestConcurrentSchedulersSendOnce(t *testing.T) {
	db := newDB(t)
	first, q, firstLog := newScheduler(db)
	second, _, secondLog := newScheduler(db)
	due := dbTime(t, db, -3*time.Second)
	addSite(t, db, 7, due)

	// The first one stops inside Send, with its transaction open.
	sent, proceed := make(chan struct{}), make(chan struct{})
	q.send = func(ctx context.Context, tx pgx.Tx, c queue.Check) error {
		err := q.Queue.Send(ctx, tx, c)
		close(sent)
		<-proceed
		return err
	}
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() { firstDone <- first.schedule(t.Context(), []int64{7}, skipLocked) }()
	select {
	case <-sent:
	case err := <-firstDone:
		t.Fatalf("the first scheduler ended before Send: %v", err)
	}
	go func() { secondDone <- second.schedule(t.Context(), []int64{7}, skipLocked) }()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Error(err)
		}
		wantQueued(t, db) // the first one has not committed yet
	case <-time.After(dbTimeout / 2):
		t.Error("the second scheduler waited for the first")
	}
	close(proceed)
	if err := <-firstDone; err != nil {
		t.Error(err)
	}

	wantQueued(t, db, queue.Check{SiteID: 7, ScheduledAt: due})
	wantNextCheck(t, db, 7, due.Add(time.Minute))
	// The second one cannot tell another scheduler from any other lock.
	if errorsIn(firstLog)+errorsIn(secondLog)+warningsIn(firstLog) != 0 || warningsIn(secondLog) != 1 {
		t.Errorf("want only a warning of the second one, got:\n%s%s", firstLog, secondLog)
	}
}

// Case 7.
func TestAfterDowntimeOneCheckIsSent(t *testing.T) {
	db := newDB(t)
	s, q, _ := newScheduler(db)
	due := dbTime(t, db, -3*time.Hour-30*time.Second)
	addSite(t, db, 7, due)
	old := queue.Check{SiteID: 7, ScheduledAt: due.Add(-time.Minute)}
	if err := pgx.BeginFunc(t.Context(), db, func(tx pgx.Tx) error {
		return q.Send(t.Context(), tx, old)
	}); err != nil {
		t.Fatal(err)
	}

	scanOnce(t, s)
	scanOnce(t, s)

	last := due.Add(3 * time.Hour) // the last missed time
	wantQueued(t, db, old, queue.Check{SiteID: 7, ScheduledAt: last})
	wantNextCheck(t, db, 7, last.Add(time.Minute))
}

// Case 8.
func TestSitesNotDueOrDisabledAreLeftAlone(t *testing.T) {
	db := newDB(t)
	s, _, log := newScheduler(db)
	later, past := dbTime(t, db, time.Hour), dbTime(t, db, -time.Hour)
	addSite(t, db, 7, later)
	addSite(t, db, 8, past)
	exec(t, db, `UPDATE sites SET disabled_at = now() WHERE id = 8`)

	scanOnce(t, s)
	// Also with a list that is out of date, for example just after disabling.
	if err := s.scheduleInBatches(t.Context(), []int64{7, 8}); err != nil {
		t.Fatal(err)
	}

	wantQueued(t, db)
	wantNextCheck(t, db, 7, later)
	wantNextCheck(t, db, 8, past)
	if log.Len() != 0 {
		t.Errorf("want an empty log, got:\n%s", log)
	}
}

// Case 9.
func TestOneScanSchedulesAllBatches(t *testing.T) {
	db := newDB(t)
	s, q, log := newScheduler(db)
	due := dbTime(t, db, -30*time.Second)
	var want []queue.Check
	for id := int64(1); id <= 120; id++ {
		at := due.Add(time.Duration(id) * time.Millisecond)
		addSite(t, db, id, at)
		if id != 60 {
			want = append(want, queue.Check{SiteID: id, ScheduledAt: at})
		}
	}
	q.send = func(ctx context.Context, tx pgx.Tx, c queue.Check) error {
		if c.SiteID == 60 {
			return errInjected
		}
		return q.Queue.Send(ctx, tx, c)
	}

	scanOnce(t, s)

	wantQueued(t, db, want...) // 119, the longest waiting first
	if errorsIn(log) != 1 {
		t.Errorf("want one error, got log:\n%s", log)
	}
	// Only the batch with site 60 fails, and it is a full one.
	if warningsIn(log) != 1 || !strings.Contains(log.String(), "sites=50 ") {
		t.Errorf("want one warning about a batch of 50, got log:\n%s", log)
	}
}

// Case 10.
func TestLostDatabaseEndsTheScanWithOneError(t *testing.T) {
	db := newDB(t)
	s, q, log := newScheduler(db)
	due := dbTime(t, db, -30*time.Second)
	for _, id := range []int64{7, 8, 9} {
		addSite(t, db, id, due)
	}

	// A database cannot refuse connections from a connection to itself.
	server, err := database.URL(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgx.Connect(t.Context(), server.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	name := db.Config().ConnConfig.Database
	if !strings.HasPrefix(name, "test_") {
		t.Fatalf("refusing to break the database %q", name)
	}
	allow := func(value string) {
		if _, err := admin.Exec(t.Context(), "ALTER DATABASE "+name+" ALLOW_CONNECTIONS "+value); err != nil {
			t.Fatal(err)
		}
	}

	sends := 0
	q.send = func(ctx context.Context, tx pgx.Tx, c queue.Check) error {
		sends++
		if sends == 1 {
			allow("false")
			// 5000: wait until the connections are gone.
			if _, err := admin.Exec(ctx, `SELECT pg_terminate_backend(pid, 5000)
				FROM pg_stat_activity WHERE datname = $1`, name); err != nil {
				t.Error(err)
			}
		}
		return q.Queue.Send(ctx, tx, c)
	}

	scanOnce(t, s)

	if errorsIn(log) != 1 || !strings.Contains(log.String(), "no answer to a ping") {
		t.Errorf("want one error about the database, got log:\n%s", log)
	}
	if warningsIn(log) != 1 {
		t.Errorf("want one warning about the batch, got log:\n%s", log)
	}
	if sends != 1 {
		t.Errorf("Send was called %d times, want 1", sends)
	}
	allow("true")
	wantQueued(t, db)
	for _, id := range []int64{7, 8, 9} {
		wantNextCheck(t, db, id, due)
	}
}

// Case 12a.
func TestLockedSiteIsSkipped(t *testing.T) {
	db := newDB(t)
	s, _, log := newScheduler(db)
	due7 := dbTime(t, db, -30*time.Second)
	due8, due9 := due7.Add(time.Second), due7.Add(2*time.Second)
	addSite(t, db, 7, due7)
	addSite(t, db, 8, due8)
	addSite(t, db, 9, due9)
	other := lock(t, db, `SELECT FROM site_states WHERE site_id = 7 FOR UPDATE`)

	start := time.Now()
	scanMustEnd(t, s)
	if took := time.Since(start); took > dbTimeout/2 {
		t.Errorf("the scan took %v, it waited for the lock", took)
	}

	sent8and9 := []queue.Check{{SiteID: 8, ScheduledAt: due8}, {SiteID: 9, ScheduledAt: due9}}
	wantQueued(t, db, sent8and9...)
	wantNextCheck(t, db, 7, due7)
	if warningsIn(log) != 1 || errorsIn(log) != 0 || !strings.Contains(log.String(), "site_ids=[7]") {
		t.Errorf("want one warning about site 7, got log:\n%s", log)
	}

	unlock(t, other)
	scanOnce(t, s)
	wantQueued(t, db, append(sent8and9, queue.Check{SiteID: 7, ScheduledAt: due7})...)
	wantNextCheck(t, db, 7, due7.Add(time.Minute))
}

// Case 12b. The batch gives up after dbTimeout, the site on its own already
// after lockTimeout, because it is a lock that it waits for.
func TestStuckTransactionIsGivenUpAfterTheTimeLimit(t *testing.T) {
	db := newDB(t)
	s, _, log := newScheduler(db)
	due := dbTime(t, db, -30*time.Second)
	addSite(t, db, 7, due)
	// Send waits for this lock.
	other := lock(t, db, `LOCK TABLE pgmq.q_checks IN ACCESS EXCLUSIVE MODE`)

	scanMustEnd(t, s)

	if errorsIn(log) != 1 || !strings.Contains(log.String(), "site_id=7 ") {
		t.Errorf("want one error about site 7, got log:\n%s", log)
	}
	unlock(t, other)
	wantQueued(t, db)
	wantNextCheck(t, db, 7, due)
}

// Case 11. synctest runs the function with a fake clock.
func TestRunScansEveryFiveSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		log := &bytes.Buffer{}
		start := time.Now()
		var scans []time.Duration
		scan := func(context.Context) error {
			scans = append(scans, time.Since(start))
			if len(scans) == 2 {
				return errInjected
			}
			return nil
		}
		done := make(chan struct{})
		go func() {
			run(ctx, slog.New(slog.NewTextHandler(log, nil)), scan)
			close(done)
		}()

		time.Sleep(12 * time.Second)
		cancel()
		<-done // synctest reports a deadlock if run does not stop

		if want := []time.Duration{0, 5 * time.Second, 10 * time.Second}; !slices.Equal(scans, want) {
			t.Errorf("scanned at %v, want %v", scans, want)
		}
		if errorsIn(log) != 1 {
			t.Errorf("want one error, got log:\n%s", log)
		}
	})
}

// Case 15.
func TestCancelStopsRunAndRollsBack(t *testing.T) {
	db := newDB(t)
	s, q, log := newScheduler(db)
	due := dbTime(t, db, -3*time.Second)
	addSite(t, db, 7, due)

	// Cancel after the real Send, with only the COMMIT left to do.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	q.send = func(ctx context.Context, tx pgx.Tx, c queue.Check) error {
		err := q.Queue.Send(ctx, tx, c)
		cancel()
		return err
	}
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return")
	}

	wantNextCheck(t, db, 7, due)
	wantQueued(t, db)
	if errorsIn(log) != 0 || warningsIn(log) != 0 {
		t.Errorf("want no errors and no warnings, got log:\n%s", log)
	}
}

// Case 16.
func TestFailedBatchIsLoggedAlthoughEverySiteSucceeds(t *testing.T) {
	db := newDB(t)
	s, q, log := newScheduler(db)
	due7 := dbTime(t, db, -30*time.Second)
	due8, due9 := due7.Add(time.Second), due7.Add(2*time.Second)
	addSite(t, db, 7, due7)
	addSite(t, db, 8, due8)
	addSite(t, db, 9, due9)
	// Only the second Send fails, when the batch has already sent one check.
	sends := 0
	q.send = func(ctx context.Context, tx pgx.Tx, c queue.Check) error {
		sends++
		if sends == 2 {
			return errInjected
		}
		return q.Queue.Send(ctx, tx, c)
	}

	scanOnce(t, s)

	wantQueued(t, db, queue.Check{SiteID: 7, ScheduledAt: due7},
		queue.Check{SiteID: 8, ScheduledAt: due8}, queue.Check{SiteID: 9, ScheduledAt: due9})
	if warningsIn(log) != 1 || errorsIn(log) != 0 ||
		!strings.Contains(log.String(), "sites=3 ") || !strings.Contains(log.String(), errInjected.Error()) {
		t.Errorf("want one warning with the count and the cause, got log:\n%s", log)
	}
}

// Case 17.
func TestLockedSiteListIsGivenUpAfterTheTimeLimit(t *testing.T) {
	db := newDB(t)
	s, _, log := newScheduler(db)
	due := dbTime(t, db, -30*time.Second)
	addSite(t, db, 7, due)
	// This lock also stops reading.
	other := lock(t, db, `LOCK TABLE site_states IN ACCESS EXCLUSIVE MODE`)

	scanMustEnd(t, s)

	if errorsIn(log) != 1 || !strings.Contains(log.String(), "list the due sites") {
		t.Errorf("want one error about the list, got log:\n%s", log)
	}
	unlock(t, other)
	wantQueued(t, db)
	wantNextCheck(t, db, 7, due)
}

// Case 18.
func TestSiteDisabledWhileLockedIsNotScheduled(t *testing.T) {
	db := newDB(t)
	s, _, log := newScheduler(db)
	due := dbTime(t, db, -30*time.Second)
	addSite(t, db, 7, due)
	other := lock(t, db, `SELECT FROM site_states WHERE site_id = 7 FOR UPDATE`)
	if _, err := other.Exec(t.Context(), `UPDATE sites SET disabled_at = now() WHERE id = 7`); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- s.scheduleInBatches(t.Context(), []int64{7}) }()
	// Commit when the scheduler has ended or waits for the lock.
	ended, err := untilLockWait(t, db, done)
	if err := other.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !ended {
		err = <-done
	}
	if err != nil {
		t.Fatal(err)
	}
	// And with the same old list after the lock is gone.
	if err := s.scheduleInBatches(t.Context(), []int64{7}); err != nil {
		t.Fatal(err)
	}

	wantQueued(t, db)
	wantNextCheck(t, db, 7, due)
	if errorsIn(log) != 0 {
		t.Errorf("want no errors, got log:\n%s", log)
	}
}

// Case 19. In a synctest bubble, the clock of the worker is in the year 2000.
func TestNowIsTheClockOfTheDatabase(t *testing.T) {
	outside := newDB(t)
	due := dbTime(t, outside, -3*time.Second)
	addSite(t, outside, 7, due)

	synctest.Test(t, func(t *testing.T) {
		// The goroutines of a pool must belong to the bubble that uses it.
		db, err := pgxpool.New(t.Context(), outside.Config().ConnString())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		s, _, log := newScheduler(db)
		scanOnce(t, s)
		if log.Len() != 0 {
			t.Errorf("want an empty log, got:\n%s", log)
		}
	})

	wantQueued(t, outside, queue.Check{SiteID: 7, ScheduledAt: due})
	wantNextCheck(t, outside, 7, due.Add(time.Minute))
}

// Case 20. The connections stay open, but nothing arrives any more.
func TestSilentDatabaseEndsTheScan(t *testing.T) {
	direct := newDB(t)
	due := dbTime(t, direct, -30*time.Second)
	addSite(t, direct, 7, due)

	dbURL, err := url.Parse(direct.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	p := newProxy(t, dbURL.Host)
	dbURL.Host = p.listener.Addr().String()
	db, err := pgxpool.New(t.Context(), dbURL.String())
	if err != nil {
		t.Fatal(err)
	}
	// Cleanups run in reverse order: the proxy closes its connections first, so
	// that db.Close does not wait for an answer.
	t.Cleanup(db.Close)
	t.Cleanup(p.close)
	s, q, log := newScheduler(db)
	q.send = func(ctx context.Context, tx pgx.Tx, c queue.Check) error {
		p.silent.Store(true)
		return q.Queue.Send(ctx, tx, c)
	}

	scanMustEnd(t, s) // the batch, the site and the ping each take dbTimeout

	if errorsIn(log) != 1 || !strings.Contains(log.String(), "no answer to a ping") {
		t.Errorf("want one error about the ping, got log:\n%s", log)
	}
	wantQueued(t, direct)
	wantNextCheck(t, direct, 7, due)
}

// Case 21. The server ends a cancelled transaction only after the scheduler has
// gone on, so the fallback meets the locks of its own batch.
func TestSitesBehindATimedOutBatchAreScheduled(t *testing.T) {
	db := newDB(t)
	s, q, log := newScheduler(db)
	due7 := dbTime(t, db, -30*time.Second)
	due8, due9 := due7.Add(time.Second), due7.Add(2*time.Second)
	addSite(t, db, 7, due7)
	addSite(t, db, 8, due8)
	addSite(t, db, 9, due9)
	// It needs 500 ms more after the cancel request.
	exec(t, db, `CREATE FUNCTION hang() RETURNS void LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_sleep(60);
		EXCEPTION WHEN query_canceled THEN PERFORM pg_sleep(0.5);
		END $$`)
	q.send = func(ctx context.Context, tx pgx.Tx, c queue.Check) error {
		if c.SiteID == 9 {
			if _, err := tx.Exec(ctx, `SELECT hang()`); err != nil {
				return err
			}
		}
		return q.Queue.Send(ctx, tx, c)
	}
	// Opening a connection for the fallback would take long enough to hide this.
	var open []*pgxpool.Conn
	for range 2 {
		c, err := db.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, c)
	}
	for _, c := range open {
		c.Release()
	}

	scanMustEnd(t, s)

	wantQueued(t, db, queue.Check{SiteID: 7, ScheduledAt: due7}, queue.Check{SiteID: 8, ScheduledAt: due8})
	wantNextCheck(t, db, 9, due9)
	if errorsIn(log) != 1 || !strings.Contains(log.String(), "site_id=9 ") ||
		warningsIn(log) != 1 || strings.Contains(log.String(), "skipped locked sites") {
		t.Errorf("want one error about site 9 and one warning about the batch, got log:\n%s", log)
	}
}

// Case 22.
func TestLockedSiteCostsTheFallbackOnlyTheLockTimeout(t *testing.T) {
	db := newDB(t)
	s, q, log := newScheduler(db)
	due7 := dbTime(t, db, -30*time.Second)
	due8, due9 := due7.Add(time.Second), due7.Add(2*time.Second)
	addSite(t, db, 7, due7)
	addSite(t, db, 8, due8)
	addSite(t, db, 9, due9)
	lock(t, db, `SELECT FROM site_states WHERE site_id = 7 FOR UPDATE`)
	// Only the batch fails.
	sends := 0
	q.send = func(ctx context.Context, tx pgx.Tx, c queue.Check) error {
		sends++
		if sends == 1 {
			return errInjected
		}
		return q.Queue.Send(ctx, tx, c)
	}

	start := time.Now()
	scanMustEnd(t, s)
	if took := time.Since(start); took > dbTimeout/2 {
		t.Errorf("the scan took %v, want about %v", took, lockTimeout)
	}

	wantQueued(t, db, queue.Check{SiteID: 8, ScheduledAt: due8}, queue.Check{SiteID: 9, ScheduledAt: due9})
	wantNextCheck(t, db, 7, due7)
	if errorsIn(log) != 1 || !strings.Contains(log.String(), "site_id=7 ") || warningsIn(log) != 1 {
		t.Errorf("want one error about site 7 and one warning about the batch, got log:\n%s", log)
	}
}

// Case 23.
func TestWaitingSchedulerSeesTheNewestRow(t *testing.T) {
	db := newDB(t)
	first, q, firstLog := newScheduler(db)
	second, _, secondLog := newScheduler(db)
	due := dbTime(t, db, -3*time.Second)
	addSite(t, db, 7, due)

	// The first one stops inside Send, with its transaction open.
	sent, proceed := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(release) // if the test fails, db.Close must not wait forever
	q.send = func(ctx context.Context, tx pgx.Tx, c queue.Check) error {
		err := q.Queue.Send(ctx, tx, c)
		close(sent)
		<-proceed
		return err
	}
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() { firstDone <- first.schedule(t.Context(), []int64{7}, skipLocked) }()
	select {
	case <-sent:
	case err := <-firstDone:
		t.Fatalf("the first scheduler ended before Send: %v", err)
	}
	go func() { secondDone <- second.schedule(t.Context(), []int64{7}, waitForLocked) }()
	if ended, err := untilLockWait(t, db, secondDone); ended {
		t.Fatalf("the second scheduler did not wait: %v", err)
	}
	release()
	for _, done := range []chan error{firstDone, secondDone} {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}

	wantQueued(t, db, queue.Check{SiteID: 7, ScheduledAt: due})
	wantNextCheck(t, db, 7, due.Add(time.Minute))
	if firstLog.Len()+secondLog.Len() != 0 {
		t.Errorf("want an empty log, got:\n%s%s", firstLog, secondLog)
	}
}

// Case 24.
func TestLockOnTheSiteItselfDoesNotMatter(t *testing.T) {
	db := newDB(t)
	s, _, log := newScheduler(db)
	due := dbTime(t, db, -3*time.Second)
	addSite(t, db, 7, due)
	lock(t, db, `SELECT FROM sites WHERE id = 7 FOR UPDATE`)

	scanMustEnd(t, s)

	wantQueued(t, db, queue.Check{SiteID: 7, ScheduledAt: due})
	wantNextCheck(t, db, 7, due.Add(time.Minute))
	if log.Len() != 0 {
		t.Errorf("want an empty log, got:\n%s", log)
	}
}

// Case 25.
func TestSkipIsNotLoggedWhenTheCommitFails(t *testing.T) {
	db := newDB(t)
	s, _, log := newScheduler(db)
	due7 := dbTime(t, db, -30*time.Second)
	due8 := due7.Add(time.Second)
	addSite(t, db, 7, due7)
	addSite(t, db, 8, due8)
	// A deferred trigger runs at COMMIT.
	exec(t, db, `CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'refused at commit'; END $$`)
	exec(t, db, `CREATE CONSTRAINT TRIGGER refuse AFTER UPDATE ON site_states
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION refuse()`)
	lock(t, db, `SELECT FROM site_states WHERE site_id = 7 FOR UPDATE`)

	scanMustEnd(t, s)

	wantQueued(t, db)
	wantNextCheck(t, db, 8, due8)
	// The errors are site 7, which stays locked, and the COMMIT of site 8.
	if warningsIn(log) != 1 || errorsIn(log) != 2 || strings.Contains(log.String(), "skipped locked sites") {
		t.Errorf("want one warning and two errors, got log:\n%s", log)
	}
}
