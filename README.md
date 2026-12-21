# SeatSwift

Movie ticket booking in Go, built to stay correct when thousands of people want the same seats at once.

The interesting part isn't the CRUD. It's what happens during a flash sale, when a payment arrives after the hold has gone, or when Redis disappears halfway through.

## Results

Measured with [`cmd/loadgen`](cmd/loadgen), which audits the database after every run. Two API processes, medians of 5 to 7 runs, everything on one laptop including the load generator.

| Scenario | Requests/s | Reserve p95 |
|---|---|---|
| Flash sale: 3,000 people for 300 seats, 200 at a time | 24,372 | 19.8 ms |
| 20,000 people for 300 seats, 400 at a time | 58,417 | 19.1 ms |
| Real bookings: 10,000 people over 100 shows | 7,085, with 2,235 paid bookings/s | 45.2 ms |

Across 45 runs and about 1.59 million sale requests, **no seat was sold twice** and every booking matched a payment. When 1,000 people went for one seat, exactly one got it, every time.

In the first two rows most requests are refusals, because a show has 300 seats. The third row is the figure for selling. [Method, caveats and a comparison with my Node.js version](docs/design/10-measurements.md).

## How it works

```mermaid
flowchart LR
    B[Browser] --> N[nginx]
    S[Stripe] -->|webhooks| N
    N --> A1[API]
    N --> A2[API]
    A1 & A2 --> R[(Redis)]
    A1 & A2 --> P[(Postgres)]
    W[Workers] --> P
    W -->|refunds| S
    W -->|email| M[SMTP]
    R -.->|live updates| A1 & A2
```

**Three layers decide who gets a seat.** Each process remembers for half a second which seats it has just seen taken. A Redis Lua script then takes every requested seat or none. Postgres decides for real, with row locks in a fixed order and constraints that make a double sale impossible to store. Only the last one is needed to be correct. The others make saying no cheap.

**Payments are applied once.** The browser and Stripe's webhook both end in one idempotent function. Money for seats that are gone is recorded and queued for refund in the same transaction that notices.

**Side effects survive crashes.** Emails and refunds are jobs, written in the same transaction as the booking. A pool of goroutines claims them with `SKIP LOCKED`, under a lease with a fencing token, so a worker that wakes up late can't overwrite someone else's result.

**Seats disappear live.** Changes fan out over Server-Sent Events with a goroutine and a bounded buffer per browser. One that falls behind is disconnected and starts again, because skipping a message would leave it wrong without knowing.

**Nothing waits for ever.** Every database, Redis and Stripe call has a deadline. Circuit breakers and bounded queues turn an overload into a quick 503.

**It says how it is.** A read-only page at `/support` shows the running commit, the health of every dependency, and what each background worker last did and when it runs next. [How it stays safe to leave public](docs/design/11-support-page.md).

## Broken on purpose

`test/chaos` starts the real binary, kills it with SIGKILL halfway through a transaction, and cuts or hangs Postgres and Redis through a proxy.

| What happens | Result |
|---|---|
| API killed inside a reservation, or while settling a payment | Nothing half done. The seats come back, or Stripe's retry finishes the job |
| One of two instances killed during a sale | Customers cut off get their answer by retrying, and nobody loses a seat they were promised |
| Redis gone during a race for one seat | One winner, from Postgres alone |
| Postgres hangs without closing a connection | 503 in bounded time, and recovery without a restart |

A test suite is only worth something if it can fail. `make safeguards` removes one protection at a time, such as the lock order or a deadline, and checks that a test notices. It covers 36 of them.

## Run it

With Docker, the whole system:

```bash
cp .env.prod.example .env.prod    # then fill it in
docker compose --env-file .env.prod -f docker-compose.prod.yml --profile demo up -d --build
```

Open http://localhost:8080. To look around without Stripe or a mail account, set `APP_ENV=development`, `MAIL_TRANSPORT=log` and `STRIPE_WEBHOOK_SECRET=whsec_local_dev`. Add `--profile monitoring` for Prometheus and Grafana.

Stripe cannot reach a laptop, so `--profile stripe` runs the Stripe CLI to forward test-mode events to the stack. Put the secret it prints into `STRIPE_WEBHOOK_SECRET` first. It stays the same for a given key:

```bash
docker run --rm stripe/stripe-cli:v1.57.0 listen --api-key sk_test_... --print-secret
```

With a test key, the payment page lists Stripe's test cards, both ones that pay and ones that are declined.

The demo profile also creates these logins, but only in development mode, because the passwords are public:

| Demo login | Password |
|---|---|
| customer@seatswift.com | customer123 |
| operator@seatswift.com | operator123 |
| admin@seatswift.com | admin123 |

### On a server

`--profile https` puts Caddy in front, which gets a certificate from Let's Encrypt and renews it. A public IP address is enough, no domain needed. Ports 80 and 443 have to be open. In `.env.prod`:

```bash
SITE_ADDRESS=203.0.113.7                  # the IP address or domain
ALLOWED_ORIGINS=https://203.0.113.7
TRUSTED_PROXIES=2                         # Caddy and nginx, so rate limits see the real visitor
WEB_PORT=127.0.0.1:8080                   # nginx is reached through Caddy only
```

```bash
docker compose --env-file .env.prod -f docker-compose.prod.yml --profile https up -d --build

# once, on an empty database: five screens and their shows. No demo logins in production
docker compose --env-file .env.prod -f docker-compose.prod.yml --profile demo run --rm seed
```

Stripe can then call `https://203.0.113.7/api/payments/webhook`. In test mode `--profile stripe` works on a server too, and needs no address at all.

For development, with Go 1.26:

```bash
docker compose up -d --wait       # Postgres and Redis
cp .env.example .env
go run ./cmd/seatswift migrate
go run ./cmd/seatswift seed
go run ./cmd/seatswift api        # and the workers, in the same process
```

## Test it

```bash
make test          # everything, with the race detector
make load          # a flash sale, then an audit
make safeguards    # do the tests notice when a protection is removed?
```

Tests use a real Postgres and Redis. Each one gets its own database, copied from a migrated template, so they run in parallel. Only Stripe and mail delivery are imitated, and Stripe's own SDK talks to the imitation. Statement coverage is about 90%. The [Postman collection](postman) covers the API from the outside.

## Layout

```
cmd/seatswift      api, worker, migrate, seed and healthcheck in one binary
cmd/loadgen        flash-sale load test with an audit
internal/booking   holds, reservations, settlement, expiry, check-in
internal/outbox    the job queue and its worker pool
internal/realtime  fan-out to browsers
internal/...       see docs/design/00-overview.md
test/chaos         killed processes and broken networks
web, deploy        frontend, nginx, Prometheus, Grafana
docs/design        what was decided, and why not something else
```

Start with the [system overview](docs/design/00-overview.md).

## Limits

There is one Postgres, one Redis and no failover. It has run on one machine, with Stripe in test mode, and has no real users.
