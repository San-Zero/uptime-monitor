// Command user creates an account or changes its password. There is no
// registration in v1, so the owner runs it on the server.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/term"

	"github.com/San-Zero/uptime-monitor/internal/account"
	"github.com/San-Zero/uptime-monitor/internal/database"
)

const usage = `usage:
  user create NAME          create an account
  user set-password NAME    change the password and log the account out everywhere

The command asks for the password: arguments would stay in the shell history`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd, err := parse(args)
	if err != nil {
		return err
	}
	dbURL, err := database.URL(os.Getenv)
	if err != nil {
		return err
	}
	if err := cmd.execute(context.Background(), dbURL, readPassword); err != nil {
		return err
	}
	fmt.Println(cmd.done)
	return nil
}

// command is what the arguments ask for. change is account.Create or
// account.SetPassword: they have the same parameters, so a field can hold either.
type command struct {
	name   string
	change func(ctx context.Context, db *pgxpool.Pool, name, password string) error
	done   string
}

func parse(args []string) (command, error) {
	if len(args) == 2 {
		switch args[0] {
		case "create":
			return command{args[1], account.Create, "account created"}, nil
		case "set-password":
			return command{args[1], account.SetPassword, "password changed, every session of the account has ended"}, nil
		}
	}
	return command{}, errors.New(usage)
}

// execute gets the function that reads a password as an argument, so that the
// tests do not need a terminal.
func (c command) execute(ctx context.Context, dbURL *url.URL, readPassword func(prompt string) (string, error)) error {
	password, err := readPassword("Password: ")
	if err != nil {
		return err
	}
	again, err := readPassword("Same password again: ")
	if err != nil {
		return err
	}
	if password != again {
		return errors.New("the two passwords are different, nothing was changed")
	}

	// From here Ctrl+C cancels the query. Before, it simply ends the program.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	db, err := pgxpool.New(ctx, dbURL.String())
	if err != nil {
		return fmt.Errorf("connect to the database: %w", err)
	}
	defer db.Close()
	return c.change(ctx, db, c.name, password)
}

// readPassword reads one line from the terminal without showing it.
func readPassword(prompt string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errors.New("run this command in a terminal, it asks for the password")
	}
	fmt.Fprint(os.Stderr, prompt)
	password, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr) // the Enter key was not shown either
	if err != nil {
		return "", fmt.Errorf("read the password: %w", err)
	}
	return string(password), nil
}
