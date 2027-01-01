// Command api serves the HTTP API described in docs/api.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/San-Zero/uptime-monitor/internal/account"
	"github.com/San-Zero/uptime-monitor/internal/api"
	"github.com/San-Zero/uptime-monitor/internal/database"
)

const (
	defaultAddr     = "127.0.0.1:8080"
	shutdownTimeout = 10 * time.Second
	cleanupInterval = time.Hour
	// The default is 1 MiB. Our requests only need a cookie and a few headers,
	// and a long path should not get as far as the log. net/http adds 4 KiB.
	maxHeaderBytes = 16 << 10
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	// ctx is cancelled on Ctrl+C or when Docker stops the container.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	addr := os.Getenv("API_ADDR")
	if addr == "" {
		addr = defaultAddr
	}

	if err := run(ctx, logger, addr); err != nil {
		logger.Error("api failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, logger *slog.Logger, addr string) error {
	dbURL, err := database.URL(os.Getenv)
	if err != nil {
		return err
	}
	// New does not connect yet. The API also starts while the database is down,
	// and answers 500 until it is back.
	db, err := pgxpool.New(ctx, dbURL.String())
	if err != nil {
		return fmt.Errorf("prepare the database connections: %w", err)
	}
	defer db.Close()
	handler, err := api.New(logger, db)
	if err != nil {
		return err
	}

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	logger.Info("api started", "addr", listener.Addr().String())

	go cleanUp(ctx, logger, func(ctx context.Context) (int64, error) {
		return account.DeleteExpiredSessions(ctx, db)
	})
	if err := serve(ctx, listener, handler); err != nil {
		return err
	}
	logger.Info("api stopped")
	return nil
}

// cleanUp deletes the expired sessions now and then every cleanupInterval, until
// ctx is cancelled. A failure is only logged: an expired session is refused
// anyway, and the next round tries again.
func cleanUp(ctx context.Context, logger *slog.Logger, deleteExpired func(context.Context) (int64, error)) {
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()
	for {
		if n, err := deleteExpired(ctx); err != nil {
			logger.Error("session cleanup failed", "error", err)
		} else if n > 0 {
			logger.Info("expired sessions deleted", "count", n)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// serve handles requests until ctx is cancelled, then lets the requests that
// are already running finish, for at most shutdownTimeout.
func serve(ctx context.Context, listener net.Listener, handler http.Handler) error {
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    maxHeaderBytes,
	}

	// The buffer lets the goroutine finish even if nobody reads the error.
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()

	select {
	case err := <-serveErr:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}

	// ctx is already cancelled, so the shutdown needs a context of its own.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shut down: %w", err)
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}
