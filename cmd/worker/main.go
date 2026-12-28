// Command worker schedules the checks, runs them and sends the alerts.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/San-Zero/uptime-monitor/internal/ssrf"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	// ctx is cancelled on Ctrl+C or when Docker stops the container.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Not used until the checks are written, but a wrong setting must already
	// stop the worker.
	allowed, err := ssrf.ParseAllowed(os.Getenv("SSRF_ALLOWED_ADDRS"))
	if err != nil {
		logger.Error("SSRF_ALLOWED_ADDRS is wrong", "error", err)
		os.Exit(1)
	}
	if len(allowed) > 0 {
		logger.Warn("internal addresses are allowed, never do this in production", "addrs", allowed)
	}

	logger.Info("worker started")
	// Nothing to do yet: the scheduler and the checks come in later changes.
	<-ctx.Done()
	logger.Info("worker stopped")
}
