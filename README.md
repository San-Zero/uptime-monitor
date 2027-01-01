# Uptime Monitor

Checks websites on a schedule and sends a Discord message when one goes down or comes back.

Status: the design is written and the code has just started. See the [requirements](docs/requirements.md), the [decisions](docs/adr), the [schema](docs/schema.md) and the [API](docs/api.md) (in Chinese).

## Development

Needs Go 1.27 or later, and Docker with Compose.

```sh
go test -race ./...
go run ./cmd/api      # needs the database, listens on 127.0.0.1:8080 or on API_ADDR
go run ./cmd/worker
```

### Database

PostgreSQL 18 with TimescaleDB and PGMQ, for local development.

```sh
cp .env.example .env            # then set DB_HOST and DB_PASSWORD
docker compose up -d --build --wait
set -a; . ./.env; set +a        # go run does not read .env itself
go run ./cmd/migrate up
docker compose exec db psql -U uptime
docker compose down             # keeps the data
docker compose down --volumes   # deletes the data
```

Several worktrees can run their own database at the same time. In each one, set **both** values in `.env`:

- `DB_HOST`: a loopback address no other worktree uses, such as `127.0.0.2` or `127.0.0.3`. The port is always 5432. On macOS, add the address first: `sudo ifconfig lo0 alias 127.0.0.2`.
- `DB_PASSWORD`: a different one in each worktree, so that a wrong `DB_HOST` fails to log in instead of changing the other worktree's data. It is only applied when the data is first created.

The worktree directories need different names, because Compose names the containers and volumes after them.

The database tests create and delete their own databases on this server. They are skipped when `DB_HOST` or `DB_PASSWORD` is not set, except in CI.

### Accounts

There is no registration. With the database settings loaded as above:

```sh
go run ./cmd/user create NAME          # asks for the password, at least 15 characters
go run ./cmd/user set-password NAME    # also logs the account out everywhere
```

Choose a login name that is hard to guess: whoever knows it can block the login by failing on purpose. Restarting the API ends a block.

### Migrations

The files are in `internal/database/migrations` and are built into `cmd/migrate`. Never change a file that has already run in production: add a new one.

When a migration fails, the version is marked as dirty and `migrate up` refuses to run until someone has looked at it:

1. `go run ./cmd/migrate version` shows the version N that failed.
2. Look in the database: did the changes of N happen?
3. If not, correct the file, run `go run ./cmd/migrate force <the version before N>` (`-1` if N is the first one) and then `up`.
4. If all of them did, run `go run ./cmd/migrate force N`.
5. If only some of them did, which is possible when a file does not run as one transaction, finish or undo them by hand first.
