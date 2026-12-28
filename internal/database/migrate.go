package database

import (
	"embed"
	"fmt"
	"io/fs"
	"net/url"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5" // registers the pgx5 scheme
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

//go:embed migrations/*.sql
var migrations embed.FS

// NewMigrator connects to the database and prepares the migrations that are
// built into the program. The caller must close it.
func NewMigrator(dbURL *url.URL) (*migrate.Migrate, error) {
	return newMigrator(dbURL, migrations)
}

// newMigrator reads the migrations directory of files.
func newMigrator(dbURL *url.URL, files fs.FS) (*migrate.Migrate, error) {
	source, err := iofs.New(files, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read the migrations: %w", err)
	}
	target := *dbURL // a copy, so that the caller's URL does not change
	target.Scheme = "pgx5"
	m, err := migrate.NewWithSourceInstance("iofs", source, target.String())
	if err != nil {
		return nil, fmt.Errorf("connect to the database: %w", err)
	}
	return m, nil
}
