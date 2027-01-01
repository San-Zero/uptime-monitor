// Package worker does the checks of the queue: it checks the site, stores the
// result and deletes the job (ADR 0001 and ADR 0003).
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/San-Zero/uptime-monitor/internal/check"
	"github.com/San-Zero/uptime-monitor/internal/queue"
	"github.com/San-Zero/uptime-monitor/internal/sitestate"
)

const (
	// A job that was taken more often than this is given up, so that one bad
	// job cannot come back forever.
	maxReads = 3
	// dbTimeout is the time limit for each use of the database. Without it, a
	// stuck database would stop the worker forever.
	dbTimeout = 5 * time.Second
)

// Checker checks one site. *check.Checker is one.
type Checker interface {
	Check(ctx context.Context, url string) (check.Result, error)
}

// Worker does check jobs. Several goroutines may use it at the same time.
type Worker struct {
	logger        *slog.Logger
	db            *pgxpool.Pool
	checker       Checker
	checks        queue.Queue[queue.Check]
	notifications queue.Queue[queue.Notification]
}

// New returns a worker. Both queues must be in db.
func New(logger *slog.Logger, db *pgxpool.Pool, checker Checker,
	checks queue.Queue[queue.Check], notifications queue.Queue[queue.Notification]) *Worker {
	return &Worker{logger: logger, db: db, checker: checker, checks: checks, notifications: notifications}
}

// Handle does one job that was taken from the queue. It returns no error: a job
// that is not finished stays in the queue and appears again later.
func (w *Worker) Handle(ctx context.Context, msg queue.Message[queue.Check]) {
	// Never log the URL of the site: it can contain a secret.
	log := w.logger.With("site_id", msg.Body.SiteID, "scheduled_at", msg.Body.ScheduledAt,
		"message_id", msg.ID, "reads", msg.Reads)
	// A panic in one job must not stop the whole worker.
	defer func() {
		if p := recover(); p != nil {
			log.Error("check job panicked", "panic", p, "stack", string(debug.Stack()))
		}
	}()

	// A cancelled ctx makes the job fail, but that is how we stop.
	if err := w.handle(ctx, log, msg); err != nil && ctx.Err() == nil {
		log.Error("check job failed", "error", err)
	}
}

func (w *Worker) handle(ctx context.Context, log *slog.Logger, msg queue.Message[queue.Check]) error {
	if msg.Reads > maxReads {
		deleted, err := w.deleteJob(ctx, log, msg.ID)
		if deleted {
			log.Error("gave up the check job, it was taken too often")
		}
		return err
	}

	url, disabled, err := w.site(ctx, msg.Body.SiteID)
	if err != nil {
		return err
	}
	if disabled {
		deleted, err := w.deleteJob(ctx, log, msg.ID)
		if deleted {
			log.Info("site is disabled, deleted its check job")
		}
		return err
	}

	result, err := w.checker.Check(ctx, url)
	if err != nil {
		// Normally the worker is stopping, and Handle logs nothing then. The job
		// stays, to be done again.
		return fmt.Errorf("check the site: %w", err)
	}
	return w.write(ctx, log, msg, result)
}

func (w *Worker) site(ctx context.Context, id int64) (url string, disabled bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()

	err = w.db.QueryRow(ctx, `SELECT url, disabled_at IS NOT NULL FROM sites WHERE id = $1`, id).Scan(&url, &disabled)
	if err != nil {
		return "", false, fmt.Errorf("read the site: %w", err)
	}
	return url, disabled, nil
}

// deleteJob deletes a job of which nothing else is stored. deleted is false when
// that failed, or when the job was already gone, which it logs itself.
func (w *Worker) deleteJob(ctx context.Context, log *slog.Logger, id queue.MessageID[queue.Check]) (deleted bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()

	err = pgx.BeginFunc(ctx, w.db, func(tx pgx.Tx) error {
		var err error
		deleted, err = w.checks.Delete(ctx, tx, id)
		return err
	})
	if err != nil {
		return false, err
	}
	if !deleted {
		log.Info("check job was already gone")
	}
	return deleted, nil
}

// write stores the result and everything that follows from it, and deletes the
// job, all in one transaction (ADR 0001).
func (w *Worker) write(ctx context.Context, log *slog.Logger, msg queue.Message[queue.Check], result check.Result) error {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()

	// What to log. It is only true after the commit.
	var afterCommit []func()

	// BeginFunc commits when the function returns nil. It rolls back when the
	// function returns an error or panics.
	err := pgx.BeginFunc(ctx, w.db, func(tx pgx.Tx) error {
		// The result comes before any lock on the site. The first result of a day
		// creates a chunk, which locks the whole table sites. Disabling a site
		// locks that table too, and then waits for the row of the site. If we
		// held that row here, both would wait for each other (a deadlock).
		tag, err := tx.Exec(ctx, `
			INSERT INTO check_results (site_id, scheduled_at, checked_at, outcome, status_code, error_kind)
			VALUES ($1, $2, $3, $4, NULLIF($5, 0), NULLIF($6, ''))
			ON CONFLICT DO NOTHING`,
			msg.Body.SiteID, msg.Body.ScheduledAt, result.CheckedAt, result.Outcome, result.StatusCode, result.ErrorKind)
		if err != nil {
			return fmt.Errorf("store the result: %w", err)
		}

		// FOR SHARE makes disabling the site wait until we have committed, but
		// not other workers. Lock sites first and site_states second. Disabling
		// and enabling (#13) must use the same order, or they can deadlock.
		var disabled bool
		if err := tx.QueryRow(ctx, `SELECT disabled_at IS NOT NULL FROM sites WHERE id = $1 FOR SHARE`,
			msg.Body.SiteID).Scan(&disabled); err != nil {
			return fmt.Errorf("lock the site: %w", err)
		}

		// No new row means that this job was done before, completely, because
		// it was one transaction.
		if tag.RowsAffected() == 1 && !disabled {
			logs, err := w.updateState(ctx, tx, log, msg.Body.SiteID, result)
			if err != nil {
				return err
			}
			afterCommit = logs
		}

		deleted, err := w.checks.Delete(ctx, tx, msg.ID)
		if err != nil {
			return err
		}
		if !deleted {
			afterCommit = append(afterCommit, func() { log.Info("check job was already gone") })
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("write the result: %w", err)
	}

	for _, logIt := range afterCommit {
		logIt()
	}
	return nil
}

// updateState applies the result to the state of the site. When the site goes
// down or recovers, it also records the outage and the notification. It returns
// what to log after the commit.
func (w *Worker) updateState(ctx context.Context, tx pgx.Tx, log *slog.Logger, siteID int64, result check.Result) ([]func(), error) {
	// The lock makes other workers wait, so that the results of one site are
	// applied one at a time.
	var state sitestate.State
	var firstFailedAt, lastCheckedAt pgtype.Timestamptz // their Time is zero for NULL
	if err := tx.QueryRow(ctx, `
		SELECT status, consecutive_failures, first_failed_at, last_checked_at
		FROM site_states WHERE site_id = $1 FOR UPDATE`, siteID).
		Scan(&state.Status, &state.ConsecutiveFailures, &firstFailedAt, &lastCheckedAt); err != nil {
		return nil, fmt.Errorf("lock the state: %w", err)
	}
	state.FirstFailedAt, state.LastCheckedAt = firstFailedAt.Time, lastCheckedAt.Time

	var logs []func()
	// Apply ignores an old result. Unknown says nothing about the site, so it
	// is never old.
	if result.Outcome != sitestate.Unknown && result.CheckedAt.Before(state.LastCheckedAt) {
		logs = append(logs, func() { log.Warn("result is older than the state, only stored it") })
	}
	state, event, err := sitestate.Apply(state, sitestate.Result{
		Outcome: result.Outcome, CheckedAt: result.CheckedAt, Cause: result.Cause(),
	})
	if err != nil {
		return nil, err
	}

	// next_check_at belongs to the scheduler.
	if _, err := tx.Exec(ctx, `
		UPDATE site_states
		SET status = $2, consecutive_failures = $3, first_failed_at = $4, last_checked_at = $5
		WHERE site_id = $1`,
		siteID, state.Status, state.ConsecutiveFailures,
		nullIfZero(state.FirstFailedAt), nullIfZero(state.LastCheckedAt)); err != nil {
		return nil, fmt.Errorf("store the state: %w", err)
	}

	// Both statements return no row when the state and the outages disagree.
	var row pgx.Row
	switch event.Kind {
	case sitestate.NoEvent:
		return logs, nil
	case sitestate.WentDown:
		// The conflict is with the index that allows one open outage per site.
		row = tx.QueryRow(ctx, `
			INSERT INTO outages (site_id, started_at, cause) VALUES ($1, $2, $3)
			ON CONFLICT (site_id) WHERE ended_at IS NULL DO NOTHING
			RETURNING id`, siteID, state.FirstFailedAt, event.Cause)
	case sitestate.Recovered:
		row = tx.QueryRow(ctx, `
			UPDATE outages SET ended_at = $2, end_reason = 'recovered'
			WHERE site_id = $1 AND ended_at IS NULL
			RETURNING id`, siteID, result.CheckedAt)
	}
	var outageID int64
	if err := row.Scan(&outageID); errors.Is(err, pgx.ErrNoRows) {
		// Keep the result and the state. Failing the job would not repair this.
		return append(logs, func() {
			log.Error("state and outages disagree, no notification", "event", event.Kind)
		}), nil
	} else if err != nil {
		return nil, fmt.Errorf("store the outage: %w", err)
	}

	var notificationID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO notifications (outage_id, kind, channel, status, created_at)
		VALUES ($1, $2, 'discord', 'pending', now())
		RETURNING id`, outageID, event.Kind).Scan(&notificationID); err != nil {
		return nil, fmt.Errorf("store the notification: %w", err)
	}
	if err := w.notifications.Send(ctx, tx, queue.Notification{NotificationID: notificationID}); err != nil {
		return nil, err
	}

	message := "site went down"
	if event.Kind == sitestate.Recovered {
		message = "site recovered"
	}
	return append(logs, func() { log.Info(message) }), nil
}

// nullIfZero stores the zero time of Go as NULL.
func nullIfZero(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: !t.IsZero()}
}
