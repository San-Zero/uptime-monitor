// Package scheduler puts a check into the queue for every site that is due.
package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/San-Zero/uptime-monitor/internal/queue"
)

const (
	scanInterval = 5 * time.Second // ADR 0001
	batchSize    = 50
	// Without a limit, a stuck database would stop the scheduler forever.
	dbTimeout = 5 * time.Second
	// How long the fallback waits for a row that is locked.
	lockTimeout = time.Second
)

// lockedRows says what to do with a site that another transaction has locked.
type lockedRows string

const (
	// For a batch: leave the site out, so that the others are not late.
	skipLocked lockedRows = "SKIP LOCKED"
	// For a single site: wait up to lockTimeout. The lock may be left over from
	// our own batch: after a timeout the server can still be ending it.
	waitForLocked lockedRows = ""
)

// Scheduler schedules the checks. Several of them can share one database.
type Scheduler struct {
	logger *slog.Logger
	db     *pgxpool.Pool
	checks queue.Queue[queue.Check]
}

// New returns a scheduler that sends to checks, a queue in db.
func New(logger *slog.Logger, db *pgxpool.Pool, checks queue.Queue[queue.Check]) *Scheduler {
	return &Scheduler{logger: logger, db: db, checks: checks}
}

// Run scans now and then every scanInterval, until ctx is cancelled.
func (s *Scheduler) Run(ctx context.Context) {
	run(ctx, s.logger, s.scan)
}

// run takes the scan as a function, so that a test can replace it.
func run(ctx context.Context, logger *slog.Logger, scan func(context.Context) error) {
	ticker := time.NewTicker(scanInterval)
	defer ticker.Stop()
	for {
		runOnce(ctx, logger, scan)
		select {
		case <-ticker.C:
		case <-ctx.Done():
		}
		// select picks at random when both are ready.
		if ctx.Err() != nil {
			return
		}
	}
}

// runOnce only logs a failure, because the next scan tries again.
func runOnce(ctx context.Context, logger *slog.Logger, scan func(context.Context) error) {
	// A cancelled ctx makes the scan fail, but that is how we stop.
	if err := scan(ctx); err != nil && ctx.Err() == nil {
		logger.Error("scan failed", "error", err)
	}
}

// scan schedules the sites that are due. It lists them only once, so that a
// site that always fails does not come back again and again.
func (s *Scheduler) scan(ctx context.Context) error {
	ids, err := s.due(ctx)
	if err != nil {
		return err
	}
	return s.scheduleInBatches(ctx, ids)
}

// due lists the sites to check, the longest waiting first. now() is the clock of
// the database, which is the same for all workers.
func (s *Scheduler) due(ctx context.Context) ([]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()

	// An error of Query also comes out of CollectRows.
	rows, _ := s.db.Query(ctx, `
		SELECT st.site_id
		FROM site_states st
		JOIN sites s ON s.id = st.site_id
		WHERE st.next_check_at <= now() AND s.disabled_at IS NULL
		ORDER BY st.next_check_at`)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("list the due sites: %w", err)
	}
	return ids, nil
}

// scheduleInBatches falls back to one site at a time when a batch fails, so that
// one bad site does not hold back the others. It returns an error only when the
// scan cannot go on.
func (s *Scheduler) scheduleInBatches(ctx context.Context, ids []int64) error {
	for batch := range slices.Chunk(ids, batchSize) {
		err := s.schedule(ctx, batch, skipLocked)
		if err == nil {
			continue
		}
		// Stopping is not a failure.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Every site may succeed alone, and then only this shows the failure.
		s.logger.Warn("scheduling a batch failed, trying one site at a time", "sites", len(batch), "error", err)
		for _, id := range batch {
			err := s.schedule(ctx, []int64{id}, waitForLocked)
			if err == nil {
				continue
			}
			// Without a database every other site would fail too. The pool can
			// not tell that apart from all its connections being busy.
			if pingErr := s.ping(ctx); pingErr != nil {
				return fmt.Errorf("no answer to a ping, the database is down or all connections are in use: %w (after: %w)", pingErr, err)
			}
			s.logger.Error("scheduling a site failed", "site_id", id, "error", err)
		}
	}
	return nil
}

// schedule moves the sites to their next time and sends their checks, all in one
// transaction (ADR 0001).
func (s *Scheduler) schedule(ctx context.Context, ids []int64, locked lockedRows) error {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()

	var skipped []int64
	// BeginFunc commits when the function returns nil, and else rolls back.
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if locked == waitForLocked {
			// true: only for this transaction.
			if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`,
				fmt.Sprintf("%dms", lockTimeout.Milliseconds())); err != nil {
				return fmt.Errorf("limit the wait for locks: %w", err)
			}
		}

		// The list may be old by now, so the subquery checks the sites again. It
		// locks their rows of site_states and checks the newest version of each,
		// so only one scheduler gets a site. The rows of sites are not locked: a
		// site that is disabled at this very moment can still get one check.
		// The next time counts from the planned one, not from now, so delays do
		// not add up. Missed minutes are skipped.
		rows, _ := tx.Query(ctx, `
			UPDATE site_states st
			SET next_check_at = st.next_check_at
				+ (floor(extract(epoch FROM now() - st.next_check_at) / 60) + 1) * interval '1 minute'
			FROM (
				SELECT x.site_id
				FROM site_states x
				JOIN sites s ON s.id = x.site_id
				WHERE x.site_id = ANY($1) AND x.next_check_at <= now() AND s.disabled_at IS NULL
				FOR UPDATE OF x `+string(locked)+`
			) due
			WHERE st.site_id = due.site_id
			RETURNING st.site_id, st.next_check_at - interval '1 minute'`, ids)
		scheduledAt := make(map[int64]time.Time, len(ids))
		var id int64
		var at time.Time
		if _, err := pgx.ForEachRow(rows, []any{&id, &at}, func() error {
			scheduledAt[id] = at
			return nil
		}); err != nil {
			return fmt.Errorf("set the next check time: %w", err)
		}

		// RETURNING has no order, so follow ids: the longest waiting first.
		var notUpdated []int64
		for _, id := range ids {
			at, updated := scheduledAt[id]
			if !updated {
				notUpdated = append(notUpdated, id)
				continue
			}
			if err := s.checks.Send(ctx, tx, queue.Check{SiteID: id, ScheduledAt: at}); err != nil {
				return err
			}
		}
		if locked != skipLocked || len(notUpdated) == 0 {
			return nil
		}
		var err error
		skipped, err = stillDue(ctx, tx, notUpdated)
		return err
	})
	if err != nil {
		return err
	}
	// Only after the commit: a batch that failed is tried again.
	if len(skipped) > 0 {
		s.logger.Warn("skipped locked sites", "site_ids", skipped)
	}
	return nil
}

// stillDue returns those of the sites that are due and enabled. For a site that
// an UPDATE with SKIP LOCKED left out, this means that it was locked.
func stillDue(ctx context.Context, tx pgx.Tx, ids []int64) ([]int64, error) {
	// An error of Query also comes out of CollectRows.
	rows, _ := tx.Query(ctx, `
		SELECT st.site_id
		FROM site_states st
		JOIN sites s ON s.id = st.site_id
		WHERE st.site_id = ANY($1) AND st.next_check_at <= now() AND s.disabled_at IS NULL
		ORDER BY st.next_check_at`, ids)
	due, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("list the skipped sites: %w", err)
	}
	return due, nil
}

func (s *Scheduler) ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	return s.db.Ping(ctx)
}
