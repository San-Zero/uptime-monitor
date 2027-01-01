package database

// NewMigratorFrom lets the tests, which are in package database_test, use
// migrations of their own. This file is only compiled for tests.
var NewMigratorFrom = newMigrator
