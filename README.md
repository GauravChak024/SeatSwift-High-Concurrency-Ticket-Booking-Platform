# SeatSwift

Movie ticket booking in Go, built to stay correct when thousands of people want the same seats at once.

This is a ground-up rewrite of my Node.js version. The HTTP contract stays the same, so the existing frontend and API collection keep working while everything behind them changes.

## Status

Foundation: configuration, Postgres access, migrations, health probes, graceful shutdown.

## Running it

You need Go 1.26 and Docker.

```bash
docker compose up -d --wait
cp .env.example .env
go run ./cmd/seatswift migrate
go run ./cmd/seatswift api
curl localhost:3000/readyz
```

## Testing

```bash
make test
```

Tests run against a real Postgres. Each one gets its own database, copied from a migrated template, so they run in parallel without sharing rows.

## Design

Decisions and the reasons behind them are in [docs/design](docs/design).
