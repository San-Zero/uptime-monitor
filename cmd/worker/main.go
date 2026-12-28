// Command worker schedules the checks, runs them and sends the alerts.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	// ctx is cancelled on Ctrl+C or when Docker stops the container.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger.Info("worker started")
	// Nothing to do yet: the scheduler and the checks come in later changes.
	<-ctx.Done()
	logger.Info("worker stopped")
}
