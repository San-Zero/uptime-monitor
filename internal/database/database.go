// Package database holds the database connection settings and the migrations.
package database

import (
	"errors"
	"net"
	"net/url"
)

// The user and the database that compose.yaml creates.
const (
	user = "uptime"
	name = "uptime"
	port = "5432"
)

// URL returns the connection URL for the DB_HOST and DB_PASSWORD settings.
// getenv is normally os.Getenv.
func URL(getenv func(string) string) (*url.URL, error) {
	host, password := getenv("DB_HOST"), getenv("DB_PASSWORD")
	if host == "" || password == "" {
		return nil, errors.New("set DB_HOST and DB_PASSWORD, see .env.example")
	}
	return &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(user, password),
		Host:   net.JoinHostPort(host, port),
		Path:   name,
	}, nil
}
