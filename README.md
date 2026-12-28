# Uptime Monitor

Checks websites on a schedule and sends a Discord message when one goes down or comes back.

Status: the design is written and the code has just started. See the [requirements](docs/requirements.md), the [decisions](docs/adr), the [schema](docs/schema.md) and the [API](docs/api.md) (in Chinese).

## Development

Needs Go 1.27 or later, and Docker with Compose.

```sh
go test -race ./...
go run ./cmd/api      # listens on 127.0.0.1:8080, or on API_ADDR
go run ./cmd/worker
```

### Database

PostgreSQL 18 with TimescaleDB and PGMQ, for local development.

```sh
cp .env.example .env            # then set DB_HOST and DB_PASSWORD
docker compose up -d --build --wait
docker compose exec db psql -U uptime
docker compose down             # keeps the data
docker compose down --volumes   # deletes the data
```

Several worktrees can run their own database at the same time. In each one, set **both** values in `.env`:

- `DB_HOST`: a loopback address no other worktree uses, such as `127.0.0.2` or `127.0.0.3`. The port is always 5432. On macOS, add the address first: `sudo ifconfig lo0 alias 127.0.0.2`.
- `DB_PASSWORD`: a different one in each worktree, so that a wrong `DB_HOST` fails to log in instead of changing the other worktree's data. It is only applied when the data is first created.

The worktree directories need different names, because Compose names the containers and volumes after them.
