# SeatSwift

Movie ticket booking in Go, built to stay correct when thousands of people want the same seats at once.

This is a ground-up rewrite of my Node.js version. The HTTP contract stays the same, so the existing frontend and API collection keep working while everything behind them changes.

## Status

Done so far: Postgres access and migrations, Redis with a circuit breaker, accounts, one-time codes, revocable sessions, rate limits, the movie catalogue and schedule, cached seat maps, the two-layer reservation engine, Stripe payments, background jobs, gate check-in, an admin API, live seat maps, the web frontend and a full Docker stack.

## Running it

You need Go 1.26 and Docker.

```bash
docker compose up -d --wait
cp .env.example .env
go run ./cmd/seatswift migrate
go run ./cmd/seatswift seed
go run ./cmd/seatswift api
curl localhost:3000/api/movies
```

## Running everything in Docker

nginx, two API instances, a worker, Postgres and Redis:

```bash
cp .env.prod.example .env.prod   # and fill it in
docker compose --env-file .env.prod -f docker-compose.prod.yml --profile demo up -d --build
```

Then open http://localhost:8080. To try it without Stripe or a mail account, set `APP_ENV=development` and `MAIL_TRANSPORT=log`.

## Testing

```bash
make test
```

Tests run against a real Postgres and Redis. Each one gets its own database, copied from a migrated template, so they run in parallel without sharing rows.

## Design

Decisions and the reasons behind them are in [docs/design](docs/design).
