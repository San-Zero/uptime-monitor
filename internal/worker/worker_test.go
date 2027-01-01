package worker

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/San-Zero/uptime-monitor/internal/check"
	"github.com/San-Zero/uptime-monitor/internal/database/dbtest"
	"github.com/San-Zero/uptime-monitor/internal/queue"
	"github.com/San-Zero/uptime-monitor/internal/sitestate"
)

var errInjected = errors.New("injected failure")

// base is the start of all times in the tests. It is in the past, so that an
// outage can end now, and has no fraction that PostgreSQL would cut off.
var base = time.Now().Add(-time.Hour).Truncate(time.Second)

func at(minute int) time.Time { return base.Add(time.Duration(minute) * time.Minute) }

func failed(minute, status int) check.Result {
	return check.Result{Outcome: sitestate.Failure, CheckedAt: at(minute), StatusCode: status}
}

func succeeded(minute int) check.Result {
	return check.Result{Outcome: sitestate.Success, CheckedAt: at(minute), StatusCode: 200}
}

type checkerFunc func(ctx context.Context, url string) (check.Result, error)

func (f checkerFunc) Check(ctx context.Context, url string) (check.Result, error) { return f(ctx, url) }

// hookQueue is the real queue of checks with a replaceable Delete.
type hookQueue struct {
	queue.Queue[queue.Check]
	delete func(ctx context.Context, tx pgx.Tx, id queue.MessageID[queue.Check]) (bool, error)
}

func (q *hookQueue) Delete(ctx context.Context, tx pgx.Tx, id queue.MessageID[queue.Check]) (bool, error) {
	if q.delete != nil {
		return q.delete(ctx, tx, id)
	}
	return q.Queue.Delete(ctx, tx, id)
}

type fixture struct {
	t      *testing.T
	db     *pgxpool.Pool
	worker *Worker
	checks *hookQueue
	log    *bytes.Buffer
	// The checker returns result, unless check is set.
	result check.Result
	check  checkerFunc
	calls  int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := pgxpool.New(t.Context(), dbtest.Migrated(t).String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	f := &fixture{t: t, db: db, log: &bytes.Buffer{}, checks: &hookQueue{Queue: queue.NewChecks(db)}}
	// The retention job of check_results runs right after the migration and locks
	// sites, because of the foreign key. While a test holds sites, the job waits,
	// and every later read of sites waits behind it. This also cancels a job that
	// already waits.
	f.exec(`SELECT remove_retention_policy('check_results')`)
	f.exec(`INSERT INTO users (login_name, password_hash, created_at) VALUES ('test', 'x', now())`)
	f.worker = f.newWorker(db)
	return f
}

func (f *fixture) newWorker(db *pgxpool.Pool) *Worker {
	checker := checkerFunc(func(ctx context.Context, url string) (check.Result, error) {
		f.calls++
		if f.check != nil {
			return f.check(ctx, url)
		}
		return f.result, nil
	})
	return New(slog.New(slog.NewTextHandler(f.log, nil)), db, checker, f.checks, queue.NewNotifications(db))
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// text returns the only column of all rows, one per line.
func (f *fixture) text(sql string) string {
	f.t.Helper()
	// An error of Query also comes out of CollectRows.
	rows, _ := f.db.Query(f.t.Context(), sql)
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func (f *fixture) want(sql, want string) {
	f.t.Helper()
	if got := f.text(sql); got != want {
		f.t.Errorf("%s\ngot  %q\nwant %q", sql, got, want)
	}
}

const (
	results       = `SELECT count(*)::text FROM check_results`
	openOutages   = `SELECT site_id::text FROM outages WHERE ended_at IS NULL ORDER BY site_id`
	outages       = `SELECT count(*)::text FROM outages`
	notifications = `SELECT kind FROM notifications ORDER BY id`
	jobs          = `SELECT count(*)::text FROM pgmq.q_checks`
	states        = `SELECT concat_ws(' ', site_id, status, consecutive_failures) FROM site_states ORDER BY site_id`
)

// dump returns everything that a job can change.
func (f *fixture) dump() string {
	f.t.Helper()
	var all []string
	for _, sql := range []string{
		`SELECT r::text FROM check_results r ORDER BY site_id, scheduled_at`,
		`SELECT s::text FROM site_states s ORDER BY site_id`,
		`SELECT o::text FROM outages o ORDER BY id`,
		`SELECT n::text FROM notifications n ORDER BY id`,
		`SELECT message::text FROM pgmq.q_notifications ORDER BY msg_id`,
		`SELECT msg_id::text FROM pgmq.q_checks ORDER BY msg_id`,
	} {
		all = append(all, f.text(sql))
	}
	return strings.Join(all, "\n--\n")
}

func (f *fixture) wantDump(want string) {
	f.t.Helper()
	if got := f.dump(); got != want {
		f.t.Errorf("the database changed:\n%s\nwant:\n%s", got, want)
	}
}

func (f *fixture) addSite(id int64, status sitestate.Status, failures int) {
	f.t.Helper()
	f.exec(`INSERT INTO sites (id, user_id, name, url, created_at) OVERRIDING SYSTEM VALUE
		SELECT $1, id, 'site', $2, now() FROM users`, id, "https://example.com/secret-"+strconv.FormatInt(id, 10))
	f.exec(`INSERT INTO site_states (site_id, status, consecutive_failures, first_failed_at, next_check_at)
		VALUES ($1, $2, $3::int, CASE WHEN $3::int > 0 THEN $4::timestamptz END, $5)`,
		id, status, failures, base, at(1000))
	// The first result of a day creates a chunk, which locks the whole table
	// sites until COMMIT. That would make others wait even without our row
	// locks, so create the chunk now. Two times, in case midnight is between.
	f.exec(`INSERT INTO check_results (site_id, scheduled_at, checked_at, outcome)
		VALUES ($1, $2, $2, 'unknown'), ($1, $3, $3, 'unknown')`, id, at(0), at(10))
	f.exec(`DELETE FROM check_results WHERE site_id = $1`, id)
}

// job sends a check of the site and takes it, like the loop of the worker.
func (f *fixture) job(site int64, minute int) queue.Message[queue.Check] {
	f.t.Helper()
	if err := pgx.BeginFunc(f.t.Context(), f.db, func(tx pgx.Tx) error {
		return f.checks.Send(f.t.Context(), tx, queue.Check{SiteID: site, ScheduledAt: at(minute)})
	}); err != nil {
		f.t.Fatal(err)
	}
	msg, ok, err := f.checks.Receive(f.t.Context(), time.Minute)
	if err != nil || !ok {
		f.t.Fatalf("receive: %v, %v", ok, err)
	}
	return msg
}

// do does a new job of the site, whose check finds result.
func (f *fixture) do(site int64, minute int, result check.Result) {
	f.t.Helper()
	f.result = result
	f.worker.Handle(f.t.Context(), f.job(site, minute))
}

func (f *fixture) logged(level string) int {
	return strings.Count(f.log.String(), "level="+level)
}

func (f *fixture) wantLogged(errorCount, warnings, infos int) {
	f.t.Helper()
	if f.logged("ERROR") != errorCount || f.logged("WARN") != warnings || f.logged("INFO") != infos {
		f.t.Errorf("want %d errors, %d warnings and %d infos, got log:\n%s", errorCount, warnings, infos, f.log)
	}
}

// handle runs Handle in the background. The channel gets nil when it returns.
func (f *fixture) handle(ctx context.Context, msg queue.Message[queue.Check]) <-chan error {
	done := make(chan error, 1)
	go func() {
		f.worker.Handle(ctx, msg)
		done <- nil
	}()
	return done
}

func wait(t *testing.T, done <-chan error, limit time.Duration) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(limit):
		t.Fatalf("did not end within %v", limit)
	}
}

// untilLockWaits returns when the work that reports to done has ended, or when
// n connections wait for a lock. It reports whether the work ended.
func (f *fixture) untilLockWaits(n int, done <-chan error) bool {
	f.t.Helper()
	deadline := time.After(dbTimeout / 2)
	for {
		select {
		case err := <-done:
			if err != nil {
				f.t.Fatal(err)
			}
			return true
		case <-deadline:
			f.t.Fatalf("fewer than %d wait for a lock", n)
		case <-time.After(10 * time.Millisecond):
		}
		if f.text(`SELECT (count(*) >= `+strconv.Itoa(n)+`)::text FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`) == "true" {
			return false
		}
	}
}

// disable does the two statements of docs/schema.md for site 7, in the order
// sites, outages. between runs after the first one.
func (f *fixture) disable(between func()) error {
	ctx := f.t.Context()
	return pgx.BeginFunc(ctx, f.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE sites SET disabled_at = now() WHERE id = 7`); err != nil {
			return err
		}
		between()
		_, err := tx.Exec(ctx, `UPDATE outages SET ended_at = now(), end_reason = 'disabled'
			WHERE site_id = 7 AND ended_at IS NULL`)
		return err
	})
}

// pause stops the first job that deletes its message, which is the last step
// before COMMIT. paused is closed when it is there; release lets it go on.
func (f *fixture) pause() (paused <-chan struct{}, release func()) {
	reached, proceed := make(chan struct{}), make(chan struct{})
	release = sync.OnceFunc(func() { close(proceed) })
	f.t.Cleanup(release) // if the test fails, db.Close must not wait forever
	var first sync.Once
	f.checks.delete = func(ctx context.Context, tx pgx.Tx, id queue.MessageID[queue.Check]) (bool, error) {
		deleted, err := f.checks.Queue.Delete(ctx, tx, id)
		first.Do(func() {
			close(reached)
			<-proceed
		})
		return deleted, err
	}
	return reached, release
}

// lock runs sql in a transaction of its own, which keeps its locks until the
// returned function is called.
func (f *fixture) lock(sql string) (unlock func()) {
	f.t.Helper()
	tx, err := f.db.Begin(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	unlock = func() { _ = tx.Rollback(context.Background()) }
	f.t.Cleanup(unlock) // this runs before db.Close, which would else wait
	if _, err := tx.Exec(f.t.Context(), sql); err != nil {
		f.t.Fatal(err)
	}
	return unlock
}

// Case 1.
func TestFailedDeleteChangesNothing(t *testing.T) {
	for name, deleteFirst := range map[string]bool{"before the delete": false, "after the delete": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.addSite(7, sitestate.Up, 1)
			msg := f.job(7, 1)
			f.result = failed(1, 500)
			before := f.dump()
			deletes := 0
			f.checks.delete = func(ctx context.Context, tx pgx.Tx, id queue.MessageID[queue.Check]) (bool, error) {
				deletes++
				if deleteFirst {
					if _, err := f.checks.Queue.Delete(ctx, tx, id); err != nil {
						return false, err
					}
				}
				return false, errInjected
			}

			f.worker.Handle(t.Context(), msg)

			f.wantDump(before)
			f.wantLogged(1, 0, 0)
			// A failed write is not tried again.
			if f.calls != 1 || deletes != 1 {
				t.Errorf("checked %d times and deleted %d times, want 1 and 1", f.calls, deletes)
			}

			f.checks.delete = nil
			f.worker.Handle(t.Context(), msg)
			f.want(results, "1")
			f.want(states, "7 down 2")
			f.want(openOutages, "7")
			f.want(notifications, "down")
			f.want(`SELECT count(*)::text FROM pgmq.q_notifications`, "1")
			f.want(jobs, "0")
		})
	}
}

// Case 2.
func TestSameJobTwiceCountsOnce(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 0)
	msg := f.job(7, 1)

	f.result = failed(1, 500)
	f.worker.Handle(t.Context(), msg)
	f.result = failed(2, 500)
	f.worker.Handle(t.Context(), msg)

	f.want(states, "7 up 1")
	f.want(notifications, "")
	f.want(results, "1")
	f.want(jobs, "0")
	f.wantLogged(0, 0, 1) // the job was already gone
}

// Case 3.
func TestConcurrentResultsOfOneSiteBothCount(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 0)
	first, second := f.job(7, 1), f.job(7, 2)
	// One result for each worker, because they run at the same time.
	firstChecked := false
	f.check = func(context.Context, string) (check.Result, error) {
		if !firstChecked {
			firstChecked = true
			return failed(1, 500), nil
		}
		return failed(2, 500), nil
	}
	paused, release := f.pause()

	firstDone := f.handle(t.Context(), first)
	select {
	case <-paused:
	case err := <-firstDone:
		t.Fatalf("the first job ended early: %v\n%s", err, f.log)
	}
	secondDone := f.handle(t.Context(), second)
	if f.untilLockWaits(1, secondDone) {
		t.Fatalf("the second job did not wait:\n%s", f.log)
	}
	release()
	wait(t, firstDone, dbTimeout)
	wait(t, secondDone, dbTimeout)

	f.want(states, "7 down 2")
	f.want(notifications, "down")
	f.wantLogged(0, 0, 1)
}

// Case 4.
func TestDisabledDuringTheCheckOnlyStoresTheResult(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 1)
	f.check = func(context.Context, string) (check.Result, error) {
		f.exec(`UPDATE sites SET disabled_at = now() WHERE id = 7`)
		return failed(1, 500), nil
	}

	f.worker.Handle(t.Context(), f.job(7, 1))

	f.want(results, "1")
	f.want(states, "7 up 1")
	f.want(outages, "0")
	f.want(notifications, "")
	f.want(jobs, "0")
	f.wantLogged(0, 0, 0)
}

// Case 5.
func TestRecoveryEndsOnlyTheOutageOfThatSite(t *testing.T) {
	f := newFixture(t)
	for _, id := range []int64{7, 8} {
		f.addSite(id, sitestate.Up, 1)
		f.do(id, 1, failed(1, 500))
	}
	f.want(openOutages, "7\n8")

	f.do(7, 2, succeeded(2))

	f.want(openOutages, "8")
}

// Case 6.
func TestJobTakenTooOftenIsGivenUp(t *testing.T) {
	for _, c := range []struct {
		reads, calls, errors int
		results              string
	}{
		{reads: 3, calls: 1, errors: 0, results: "1"},
		{reads: 4, calls: 0, errors: 1, results: "0"},
	} {
		t.Run(strconv.Itoa(c.reads), func(t *testing.T) {
			f := newFixture(t)
			f.addSite(7, sitestate.Up, 0)
			msg := f.job(7, 1)
			msg.Reads = c.reads
			f.result = succeeded(1)

			f.worker.Handle(t.Context(), msg)

			if f.calls != c.calls {
				t.Errorf("checked %d times, want %d", f.calls, c.calls)
			}
			f.want(results, c.results)
			f.want(jobs, "0")
			f.wantLogged(c.errors, 0, 0)
		})
	}
}

// Case 7.
func TestStopDuringTheCheckKeepsTheJob(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 1)
	msg := f.job(7, 1)
	before := f.dump()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.check = func(ctx context.Context, _ string) (check.Result, error) {
		cancel()
		return check.Result{}, ctx.Err()
	}

	f.worker.Handle(ctx, msg)

	f.wantDump(before)
	f.wantLogged(0, 0, 0)
}

// Case 8.
func TestDisabledSiteIsNotChecked(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 1)
	f.exec(`UPDATE sites SET disabled_at = now() WHERE id = 7`)

	f.do(7, 1, failed(1, 500))

	if f.calls != 0 {
		t.Errorf("checked %d times, want 0", f.calls)
	}
	f.want(results, "0")
	f.want(jobs, "0")
	f.wantLogged(0, 0, 1)
}

// Case 9.
func TestDisablingDuringTheWriteWaits(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 1)
	f.result = failed(1, 500)
	paused, release := f.pause()
	done := f.handle(t.Context(), f.job(7, 1))
	select {
	case <-paused:
	case err := <-done:
		t.Fatalf("the job ended early: %v\n%s", err, f.log)
	}

	disabled := make(chan error, 1)
	go func() { disabled <- f.disable(func() {}) }()
	if f.untilLockWaits(1, disabled) {
		t.Error("disabling did not wait for the write")
		release()
		wait(t, done, dbTimeout)
	} else {
		release()
		wait(t, done, dbTimeout)
		wait(t, disabled, dbTimeout)
	}

	f.want(outages, "1")
	f.want(openOutages, "")
}

// Case 10.
func TestPanicLeavesNothingBehind(t *testing.T) {
	for _, where := range []string{"in the check", "in the transaction"} {
		t.Run(where, func(t *testing.T) {
			f := newFixture(t)
			f.addSite(7, sitestate.Up, 1)
			// With one connection, the next job only works if it was given back.
			config := f.db.Config()
			config.MaxConns = 1
			one, err := pgxpool.NewWithConfig(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(one.Close)
			f.worker = f.newWorker(one)
			msg := f.job(7, 1)
			f.result = failed(1, 500)
			before := f.dump()
			if where == "in the check" {
				f.check = func(context.Context, string) (check.Result, error) { panic("boom") }
			} else {
				f.checks.delete = func(ctx context.Context, tx pgx.Tx, id queue.MessageID[queue.Check]) (bool, error) {
					if _, err := f.checks.Queue.Delete(ctx, tx, id); err != nil {
						return false, err
					}
					panic("boom")
				}
			}

			f.worker.Handle(t.Context(), msg)

			f.wantDump(before)
			f.wantLogged(1, 0, 0)
			if !strings.Contains(f.log.String(), "panic=boom") || !strings.Contains(f.log.String(), "stack=") {
				t.Errorf("want the panic and its stack, got log:\n%s", f.log)
			}

			f.check, f.checks.delete = nil, nil
			f.worker.Handle(t.Context(), msg)
			f.want(states, "7 down 2")
			f.want(jobs, "0")
		})
	}
}

// Case 11.
func TestStateAndOutagesDisagree(t *testing.T) {
	for _, c := range []struct {
		name       string
		status     sitestate.Status
		failures   int
		openOutage bool
		result     check.Result
		state      string
		outages    string
	}{
		{"up with an open outage", sitestate.Up, 1, true, failed(1, 500), "7 down 2", "1"},
		{"down without an outage", sitestate.Down, 2, false, succeeded(1), "7 up 0", "0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.addSite(7, c.status, c.failures)
			if c.openOutage {
				f.exec(`INSERT INTO outages (site_id, started_at, cause) VALUES (7, $1, '500')`, base)
			}

			f.do(7, 1, c.result)

			f.want(results, "1")
			f.want(states, c.state)
			f.want(outages, c.outages)
			f.want(notifications, "")
			f.want(jobs, "0")
			f.wantLogged(1, 0, 0)
		})
	}
}

// Case 12.
func TestStuckDatabaseIsGivenUpAfterTheTimeLimit(t *testing.T) {
	for name, sql := range map[string]string{
		// This lock also stops reading.
		"reading the site": `LOCK TABLE sites IN ACCESS EXCLUSIVE MODE`,
		"writing":          `SELECT FROM site_states WHERE site_id = 7 FOR UPDATE`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.addSite(7, sitestate.Up, 1)
			msg := f.job(7, 1)
			f.result = failed(1, 500)
			before := f.dump()
			unlock := f.lock(sql)

			start := time.Now()
			wait(t, f.handle(t.Context(), msg), 2*dbTimeout)
			if took := time.Since(start); took < dbTimeout {
				t.Errorf("gave up after %v, want %v", took, dbTimeout)
			}

			unlock()
			f.wantDump(before)
			f.wantLogged(1, 0, 0)
		})
	}
}

// Case 13.
func TestStopDuringTheWriteRollsBack(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 1)
	msg := f.job(7, 1)
	f.result = failed(1, 500)
	before := f.dump()
	unlock := f.lock(`SELECT FROM site_states WHERE site_id = 7 FOR UPDATE`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := f.handle(ctx, msg)
	if f.untilLockWaits(1, done) {
		t.Fatalf("the write did not wait:\n%s", f.log)
	}

	cancel()
	wait(t, done, dbTimeout/5)

	unlock()
	f.wantDump(before)
	f.wantLogged(0, 0, 0)
}

// Case 14.
func TestDownAndRecovery(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Pending, 0)
	timedOut := check.Result{Outcome: sitestate.Failure, CheckedAt: at(2), ErrorKind: check.Timeout}
	// The time of the state, as minutes after base; "-" is NULL.
	state := `SELECT concat_ws(' ', status, consecutive_failures,
		coalesce((extract(epoch FROM first_failed_at - $base) / 60)::int::text, '-'),
		(extract(epoch FROM last_checked_at - $base) / 60)::int,
		(extract(epoch FROM next_check_at - $base) / 60)::int) FROM site_states`
	state = strings.ReplaceAll(state, "$base", "to_timestamp("+strconv.FormatInt(base.Unix(), 10)+")")

	for i, step := range []struct {
		result check.Result
		state  string
	}{
		{failed(1, 500), "pending 1 1 1 1000"},
		{timedOut, "down 2 1 2 1000"},
		{failed(3, 404), "down 3 1 3 1000"},
		{succeeded(4), "up 0 - 4 1000"},
	} {
		f.do(7, i+1, step.result)
		f.want(state, step.state)
	}

	minutes := func(column string) string {
		return "(extract(epoch FROM " + column + " - to_timestamp(" + strconv.FormatInt(base.Unix(), 10) + ")) / 60)::int"
	}
	f.want(`SELECT concat_ws(' ', site_id, `+minutes("scheduled_at")+`, `+minutes("checked_at")+`, outcome,
		coalesce(status_code::text, '-'), coalesce(error_kind, '-')) FROM check_results ORDER BY scheduled_at`,
		"7 1 1 failure 500 -\n7 2 2 failure - timeout\n7 3 3 failure 404 -\n7 4 4 success 200 -")
	f.want(`SELECT concat_ws(' ', site_id, `+minutes("started_at")+`, `+minutes("ended_at")+`, cause, end_reason)
		FROM outages`, "7 1 4 timeout recovered")
	f.want(`SELECT concat_ws(' ', n.kind, n.channel, n.status, n.outage_id = o.id,
		n.created_at > now() - interval '1 minute', n.sent_at IS NULL)
		FROM notifications n, outages o ORDER BY n.id`,
		"down discord pending t t t\nrecovered discord pending t t t")
	f.want(`SELECT message->>'notification_id' FROM pgmq.q_notifications ORDER BY msg_id`,
		f.text(`SELECT id::text FROM notifications ORDER BY id`))
	f.want(jobs, "0")
	f.wantLogged(0, 0, 2)
	if !strings.Contains(f.log.String(), "site went down") || !strings.Contains(f.log.String(), "site recovered") {
		t.Errorf("want both events, got log:\n%s", f.log)
	}
}

// Case 15.
func TestOldResultIsOnlyStored(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 1)
	f.exec(`UPDATE site_states SET last_checked_at = $1`, at(5))
	before := f.text(`SELECT s::text FROM site_states s`)

	f.do(7, 1, failed(1, 500))

	f.want(results, "1")
	f.want(`SELECT s::text FROM site_states s`, before)
	f.want(notifications, "")
	f.want(jobs, "0")
	f.wantLogged(0, 1, 0)
}

// Case 16.
func TestUnknownChangesNothing(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 1)
	// Newer than the result, which still does not make it old.
	f.exec(`UPDATE site_states SET last_checked_at = $1`, at(5))
	before := f.text(`SELECT s::text FROM site_states s`)

	f.do(7, 1, check.Result{Outcome: sitestate.Unknown, CheckedAt: at(1), ErrorKind: check.DNS})

	f.want(`SELECT concat_ws(' ', outcome, coalesce(status_code::text, '-'), error_kind) FROM check_results`,
		"unknown - dns")
	f.want(`SELECT s::text FROM site_states s`, before)
	f.want(jobs, "0")
	f.wantLogged(0, 0, 0)
}

// Case 17.
func TestJobThatIsAlreadyGoneStillStoresTheResult(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 0)
	msg := f.job(7, 1)
	f.exec(`SELECT pgmq.delete('checks', $1::bigint)`, msg.ID)
	f.result = failed(1, 500)

	f.worker.Handle(t.Context(), msg)

	f.want(results, "1")
	f.want(states, "7 up 1")
	f.wantLogged(0, 0, 1)
}

// The first result of a day creates a chunk, which needs a lock on the whole
// table sites, while the site is being disabled.
func TestDisablingWhileANewChunkIsCreated(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 1)
	f.result = failed(1, 500)
	const threeDaysAgo = -3 * 24 * 60
	day := "'" + at(threeDaysAgo).Format(time.RFC3339) + "'"
	chunk := `SELECT count(*)::text FROM timescaledb_information.chunks
		WHERE hypertable_name = 'check_results' AND range_start <= ` + day + ` AND range_end > ` + day
	f.want(chunk, "0")

	// Stop the job at its INSERT, so that the disabling starts in the middle of
	// the transaction.
	unlock := f.lock(`LOCK TABLE check_results IN SHARE MODE`)
	done := f.handle(t.Context(), f.job(7, threeDaysAgo))
	if f.untilLockWaits(1, done) {
		t.Fatalf("the job did not wait:\n%s", f.log)
	}

	updated, disabled := make(chan error, 1), make(chan error, 1)
	commit := make(chan struct{})
	release := sync.OnceFunc(func() { close(commit) })
	t.Cleanup(release)
	go func() {
		disabled <- f.disable(func() {
			updated <- nil
			<-commit
		})
	}()
	// Until the site is updated, or also the disabling waits.
	f.untilLockWaits(2, updated)
	unlock()
	// Commit when the job has ended or waits for the disabling.
	ended := f.untilLockWaits(1, done)
	release()
	if !ended {
		wait(t, done, 2*dbTimeout)
	}
	wait(t, disabled, dbTimeout)

	f.want(chunk, "1")
	f.want(results, "1")
	f.want(states, "7 up 1")
	f.want(openOutages, "")
	f.want(jobs, "0")
	f.wantLogged(0, 0, 0)
}

// An error of Check without a stopping worker should not happen, so it is logged.
func TestCheckErrorWithoutStoppingIsLogged(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 1)
	msg := f.job(7, 1)
	before := f.dump()
	f.check = func(context.Context, string) (check.Result, error) { return check.Result{}, errInjected }

	f.worker.Handle(t.Context(), msg)

	f.wantDump(before)
	f.wantLogged(1, 0, 0)
}

// The other path, with a result to store, is case 17.
func TestJobThatIsAlreadyGoneIsNotReportedAsDeleted(t *testing.T) {
	for _, c := range []struct {
		name, setup string
		reads       int
	}{
		{"taken too often", `SELECT 1`, 4},
		{"disabled", `UPDATE sites SET disabled_at = now()`, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.addSite(7, sitestate.Up, 0)
			msg := f.job(7, 1)
			msg.Reads = c.reads
			f.exec(c.setup)
			f.exec(`SELECT pgmq.delete('checks', $1::bigint)`, msg.ID)

			f.worker.Handle(t.Context(), msg)

			f.wantLogged(0, 0, 1)
			if !strings.Contains(f.log.String(), "check job was already gone") {
				t.Errorf("want the job to be reported as gone, got log:\n%s", f.log)
			}
		})
	}
}

// Case 18.
func TestMissingSiteFailsTheJob(t *testing.T) {
	f := newFixture(t)

	f.do(99, 1, succeeded(1))

	if f.calls != 0 {
		t.Errorf("checked %d times, want 0", f.calls)
	}
	f.want(jobs, "1")
	f.wantLogged(1, 0, 0)
}

// Case 19. None of the logs about what was done may appear when it was not.
func TestNothingIsReportedWhenTheCommitFails(t *testing.T) {
	for _, c := range []struct {
		name   string
		setup  string
		reads  int
		result check.Result
	}{
		{"old result", `UPDATE site_states SET last_checked_at = now()`, 1, failed(1, 500)},
		{"disagreement", `INSERT INTO outages (site_id, started_at, cause) VALUES (7, now() - interval '2 hours', '500')`, 1, failed(1, 500)},
		{"went down", `SELECT 1`, 1, failed(1, 500)},
		{"recovered", `WITH o AS (INSERT INTO outages (site_id, started_at, cause) VALUES (7, now() - interval '2 hours', '500'))
			UPDATE site_states SET status = 'down'`, 1, succeeded(1)},
		{"job already gone", `SELECT pgmq.purge_queue('checks')`, 1, succeeded(1)},
		{"disabled", `UPDATE sites SET disabled_at = now()`, 1, succeeded(1)},
		{"taken too often", `SELECT 1`, 4, succeeded(1)},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.addSite(7, sitestate.Up, 1)
			msg := f.job(7, 1)
			msg.Reads = c.reads
			f.result = c.result
			f.exec(c.setup)
			before := f.dump()
			// A deferred trigger runs at COMMIT. Every transaction of the
			// worker deletes a message, and a write also updates the state.
			f.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'refused at commit'; END $$`)
			f.exec(`CREATE CONSTRAINT TRIGGER refuse AFTER UPDATE ON site_states
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION refuse()`)
			f.exec(`CREATE CONSTRAINT TRIGGER refuse AFTER DELETE ON pgmq.q_checks
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION refuse()`)

			f.worker.Handle(t.Context(), msg)

			f.wantDump(before)
			f.wantLogged(1, 0, 0)
			if !strings.Contains(f.log.String(), "refused at commit") {
				t.Errorf("want the COMMIT to fail, got log:\n%s", f.log)
			}
		})
	}
}

// Case 20.
func TestLogNeverContainsTheURL(t *testing.T) {
	f := newFixture(t)
	f.addSite(7, sitestate.Up, 0)
	f.do(7, 1, failed(1, 500))
	f.do(7, 2, failed(2, 500))
	f.do(7, 3, succeeded(3))
	f.checks.delete = func(context.Context, pgx.Tx, queue.MessageID[queue.Check]) (bool, error) {
		return false, errInjected
	}
	f.do(7, 4, succeeded(4))
	f.checks.delete = nil
	f.exec(`UPDATE sites SET disabled_at = now()`)
	f.do(7, 5, succeeded(5))

	f.wantLogged(1, 0, 3)
	if log := f.log.String(); strings.Contains(log, "example.com") || strings.Contains(log, "secret") {
		t.Errorf("the log contains the URL:\n%s", log)
	}
}
