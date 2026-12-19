# 4. The reservation engine

The problem: thousands of people ask for the same few seats within seconds. Each seat must be sold once, a request for several seats must get all or none, and the answer has to be quick either way.

## Two layers

```mermaid
sequenceDiagram
    participant C as Client
    participant R as Redis
    participant P as Postgres

    C->>R: Lua script: take every seat or none
    alt Someone else holds one
        R-->>C: 409, Postgres never involved
    else Taken
        C->>P: BEGIN
        C->>P: One batch: replay, show, pending, limit, lock seats in ID order
        C->>P: One statement: reservation, seats, history
        P-->>C: COMMIT
        C->>R: One pipeline: new seat map version
    end
```

**Postgres decides.** `SELECT ... FOR UPDATE` on the seat rows, plus constraints that make bad states impossible to store. This layer is correct by itself, and the tests run the whole suite with Redis switched off to prove it.

**Redis rejects early.** In a sale most requests lose. Without this layer every loser takes a connection and queues behind a row lock to find that out.

### Why not just one of them?

| Option | Problem |
|---|---|
| Redis alone | A failover or a lost key sells a seat twice |
| Postgres alone | Correct, but losers use the same connections as winners |
| A Go mutex per seat | Only protects one process. With two instances it protects nothing |
| `SERIALIZABLE` isolation | Correct, but contention shows up as retries, which is the worst moment for them |
| Optimistic versioning | Fine for rare conflicts. Here conflict is the normal case |
| A queue per show | Works, and gives fairness. It also makes every request asynchronous, and one worker becomes the limit |

## No deadlocks

Two transactions that lock the same rows in opposite orders deadlock. So there is one order everywhere:

1. Seats are locked in ID order (`ORDER BY id FOR UPDATE`).
2. Cancelling, expiring and paying lock the reservation first, then its seats.
3. Reserving locks only the seats it was asked for.

Rule 3 hides a trap. Suppose a request meets a seat whose hold has lapsed but hasn't been swept. Releasing that booking means locking its *other* seats too, which may have lower IDs than the ones already locked. So the request rolls back, releases the lapsed booking in its own transaction, and tries again.

## Losers never reach Postgres

A hold's value is `<user>|<token>`. When a request is blocked, the owner says whose hold it is:

- **A stranger's:** the request lost. It gets a 409 without a query.
- **The user's own:** it could be a retry, so Postgres is asked for the earlier answer.

My Node.js version checked for a retry and a pending booking *before* asking Redis. That meant every loser still cost three queries, which is most of what the Redis layer was meant to save.

## Holds that outlive their owner

Redis and Postgres can't commit together, so a process that dies between them leaves a hold on a free seat. Left alone, the seat is off sale until the key expires.

When an old hold blocks someone, the seat is checked in Postgres and the key is removed if the seat is really free. "Old" means older than any reservation can take, and the configuration refuses to start if that isn't true. A younger hold is never questioned, because its owner may still be inside a transaction where the seat looks free to everyone else.

The check runs at most once every two seconds per seat across all instances, so a crowd of losers can't turn it into load.

## Retries

A client that gets no answer can't know whether the booking happened. With an `Idempotency-Key`, it can ask again and get the first answer. Keys belong to a user, and reusing one for different seats is a 422.

Parallel duplicates are the hard case. Both share an owner, so both pass Redis. One commits, and the other fails on a constraint, finds the first one's stored answer, and returns that.

## Round trips

The time a row stays locked is mostly network. pgx sends the five reads and locks as one batch, and the three writes are one statement with data-modifying CTEs. With `BEGIN` and `COMMIT`, a reservation is five round trips where the Node.js version used twelve.

## Proving the tests work

`go run ./scripts/safeguards` copies the module, removes one safeguard at a time, such as the lock order, and checks that a test fails. A removal nobody notices is a hole in the tests.
