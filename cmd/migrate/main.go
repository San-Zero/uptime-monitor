// Command migrate changes the database schema. A deployment runs it before it
// replaces the worker and the API, and stops if it fails.
package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"

	"github.com/golang-migrate/migrate/v4"

	"github.com/San-Zero/uptime-monitor/internal/database"
)

const usage = `usage:
  migrate up         apply the migrations that are missing
  migrate version    show the current version
  migrate force N    after a failure: record version N as clean, without running any SQL`

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger, os.Args[1:]); err != nil {
		logger.Error("migrate failed", "error", err)
		os.Exit(1)
	}
}

// run returns a named error, so that the deferred function can add the error of
// closing the connection to it.
func run(logger *slog.Logger, args []string) (err error) {
	command, version, err := parse(args)
	if err != nil {
		return err
	}
	dbURL, err := database.URL(os.Getenv)
	if err != nil {
		return err
	}
	m, err := database.NewMigrator(dbURL)
	if err != nil {
		return err
	}
	defer func() {
		sourceErr, dbErr := m.Close()
		err = errors.Join(err, sourceErr, dbErr)
	}()

	switch command {
	case "up":
		if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
			return fmt.Errorf("apply the migrations: %w", err)
		}
	case "force":
		if err := m.Force(version); err != nil {
			return fmt.Errorf("force version %d: %w", version, err)
		}
	}

	current, dirty, err := m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		logger.Info("no migration has been applied")
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the version: %w", err)
	}
	logger.Info("schema version", "version", current, "dirty", dirty)
	return nil
}

// parse checks the arguments before anything connects to the database. version
// is only used by force.
func parse(args []string) (command string, version int, err error) {
	switch {
	case len(args) == 1 && (args[0] == "up" || args[0] == "version"):
		return args[0], 0, nil
	case len(args) == 2 && args[0] == "force":
		// -1 is how golang-migrate writes "no migration applied".
		version, err := strconv.Atoi(args[1])
		if err != nil || version == 0 || version < -1 {
			return "", 0, fmt.Errorf("invalid version %q: want -1 (no migration) or a migration number", args[1])
		}
		return args[0], version, nil
	default:
		return "", 0, errors.New(usage)
	}
}
