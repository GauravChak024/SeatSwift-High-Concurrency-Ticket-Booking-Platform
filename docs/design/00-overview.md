# System overview

Start here. The numbered documents go into each part.

## The problem

Sell cinema seats when thousands of people want the same ones at the same moment.

**It must**

1. Never sell a seat twice, whatever fails.
2. Hold seats for ten minutes while someone pays, all of them or none.
3. Never keep money for seats the customer didn't get.
4. Show seats going as they go.
5. Answer quickly, even when the answer is no.

**It doesn't try to**

- Assign seats fairly by arrival time. Whoever's request commits first wins.
- Survive the loss of its one Postgres server. That needs a replica and failover, which this doesn't have.

## Rough sizes

| | |
|---|---|
| Seats on the schedule | 5 screens × 300 seats × 4 shows × 14 days = 84,000 |
| Ordinary day, full house | 6,000 tickets, so one booking every few seconds |
| A popular release | 300 seats, and perhaps 20,000 people in the first minute |
| What most requests want | The seat map |
| What most attempts get | A refusal |

The ordinary day needs nothing clever. Everything here is for the minute after a popular film goes on sale, and in that minute nearly all the work is saying no. So the design is shaped around refusing cheaply and confirming carefully.

## High-level design

```mermaid
flowchart TB
    U[Browsers] --> N[nginx]
    ST[Stripe] -->|webhooks| N
    N --> A1[API]
    N --> A2[API]
    subgraph shared
        R[(Redis<br/>holds, cached maps,<br/>pub/sub, limits, codes)]
        P[(Postgres<br/>source of truth,<br/>and the job queue)]
    end
    A1 & A2 --> R
    A1 & A2 --> P
    W[Workers] --> P
    W --> R
    W -->|refunds| ST
    W -->|email| M[SMTP]
```

**Postgres is the only source of truth.** Redis can be emptied or switched off at any moment. The system gets slower, and signup codes stop working, but nothing is sold twice. Every choice between the two follows from that.

### Why one service and not several?

Booking, payment and seats change together, and one transaction makes that simple. Split across services it becomes a saga: compensating actions, and states where a seat is paid for but not yet booked. That is worth it when teams or scaling needs pull apart. Here neither does. Packages keep the boundaries clear, and the outbox is the natural place to cut if one ever moves out.

## Data model

```mermaid
erDiagram
    users ||--o{ reservations : makes
    movies ||--o{ shows : has
    screens ||--o{ shows : hosts
    screens ||--o{ seats : contains
    shows ||--o{ seat_instances : sells
    seats ||--o{ seat_instances : "is sold as"
    reservations |o--o{ seat_instances : "owns now"
    reservations ||--|{ reservation_seats : "covered, for ever"
    reservations ||--o{ payments : "paid by"
```

`seat_instances` is one seat at one show. It is the row everything locks.

The database enforces the rules itself, so a bug in the code can't break them:

| Rule | How |
|---|---|
| A seat that isn't free has an owner | `CHECK ((status = 'free') = (reservation_id IS NULL))` |
| Only a held seat has a deadline | `CHECK ((status = 'held') = (hold_until IS NOT NULL))` |
| One unfinished checkout per person | Partial unique index on `user_id` where `status = 'pending'` |
| A payment is recorded once | Unique on provider and payment ID |
| A job is queued once | Unique `dedupe_key` |
| History can't be deleted by accident | Foreign keys without `CASCADE` |

`reservation_seats` looks like a duplicate of `seat_instances.reservation_id`, but it isn't. Ownership changes when a hold lapses, and history must not.

### States

```mermaid
stateDiagram-v2
    [*] --> pending: reserve
    pending --> confirmed: paid
    pending --> cancelled: customer cancels
    pending --> expired: ten minutes pass
    confirmed --> checked_in: everyone is in
```

There is no way back from `expired` to `confirmed`. A payment that arrives late is refunded.

## Low-level design

### Packages

| Package | Job |
|---|---|
| `app` | Builds everything and owns startup and shutdown order |
| `httpapi` | Routes, validation, and turning errors into responses |
| `booking` | Holds, reserving, settling, expiry, check-in |
| `payment` | Stripe and its webhooks |
| `catalog`, `seatmap` | The line-up and schedule, and the cached seat map |
| `outbox`, `worker` | The job queue and what runs on it |
| `realtime` | Fan-out to browsers |
| `auth` | Accounts, sessions and codes |
| `postgres`, `redisx`, `breaker`, `ttlcache`, `ratelimit` | Infrastructure with limits built in |
| `ops`, `buildinfo` | The support page's answers, and which code is running |
| `config`, `apperr`, `logging`, `metrics`, `mail`, `ist` | Settings checked at startup, errors that know their HTTP status, logs, metrics, email, and Indian time |

### Patterns, and why each is there

| Pattern | Where | Why |
|---|---|---|
| Transactional outbox | `outbox` | An email can't be lost between a commit and a send |
| Lease with a fencing token | `outbox` | A worker that wakes up late can't overwrite the new owner's result |
| Worker pool | `outbox` | Bounded concurrency. A goroutine per job would open a connection per job |
| Circuit breaker | `breaker`, round Redis and Stripe | A few requests pay for a timeout, not all of them |
| Bulkhead | Separate pools for API and workers, a semaphore on bcrypt | One kind of work can't starve another |
| Cache-aside with versioned keys | `seatmap` | A slow reader can't put stale data back |
| Single flight | `seatmap`, `auth` | A crowd of misses is one query |
| Publish and subscribe | `realtime` | Instances don't need to know about each other |
| Idempotency key | `booking`, `payment` | Retrying is always safe |
| Sliding-window rate limit | `ratelimit` | Shared by every instance. Logins are charged for failures, and requests that send an email for every attempt, because there the success is what costs |
| Passive health checks | `ops` | The status page reports what real calls saw. Probing Stripe on every view would let strangers spend its quota |
| Dependency injection by hand | `app` | Constructor calls, checked by the compiler. A framework would hide the order things start in |
| Functional options | `app.Option` | Tests swap the mail sender and nothing else |

### Patterns left out on purpose

- **Repository interfaces for every table.** There is one database, and the tests use a real one. An interface with one implementation is only indirection, and a mock would hide exactly the bugs that matter here: locking and isolation.
- **Event sourcing.** The history needed is small, and `reservation_seats` and `payments` already hold it.
- **CQRS.** The seat map cache is the one read model worth having.
- **A distributed lock such as Redlock.** It would add a second opinion about who owns a seat. Row locks already decide that, in the same place as the data.

## Documents

1. [Foundation](01-foundation.md)
2. [Accounts, sessions and Redis](02-accounts.md)
3. [Catalogue and seat maps](03-catalogue-and-seat-maps.md)
4. [The reservation engine](04-reservation-engine.md)
5. [Payments](05-payments.md)
6. [Background work](06-background-work.md)
7. [Live seat maps](07-live-seat-maps.md)
8. [Overload and failure](08-overload-and-failure.md)
9. [Deployment and the frontend](09-deployment.md)
10. [Measurements](10-measurements.md)
11. [The support page](11-support-page.md)
