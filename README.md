# Uptime Monitor

Checks websites on a schedule and sends a Discord message when one goes down or comes back.

Status: the design is written and the code has just started. See the [requirements](docs/requirements.md), the [decisions](docs/adr), the [schema](docs/schema.md) and the [API](docs/api.md) (in Chinese).

## Development

Needs Go 1.27 or later.

```sh
go test -race ./...
go run ./cmd/api      # listens on 127.0.0.1:8080, or on API_ADDR
go run ./cmd/worker
```
