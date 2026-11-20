# 1. Foundation

## Shape

One binary with subcommands, one module, packages under `internal/` split by what they do. `internal/app` is the composition root: the only package that knows about all the others.

Dependencies point inwards. `httpapi` calls domain packages, domain packages call `postgres`, and nothing calls back up. An interface is declared where it is used, so `httpapi` asks for a `Pinger` and doesn't care that Postgres provides it.

## Decisions

**Standard library routing.** Since Go 1.22, `net/http` matches methods and path parameters. A framework would add a second context type and its own middleware shape for very little. The mux also records the matched pattern on the request, which is what the latency metric is labelled with.

**Handlers return errors.** A handler is `func(w, r) error`. One function maps errors to responses, so there is one place to check that SQL never reaches a client.

**pgx without an ORM.** The important queries here are lock order, partial indexes and `SKIP LOCKED`. An ORM hides exactly those parts. pgx also gives batching, which sends several statements in one round trip.

**Bounded waiting for a connection.** The pool has two limits: how long a caller waits, and how many callers may hold or wait for a connection. Past either one the request gets a 503 with `Retry-After`. An unbounded queue looks kinder, but the requests at the back time out anyway after using up memory and time.

**A transaction outlives its caller.** `InTx` detaches from the request context once it has a connection, and applies its own deadline. If a browser disconnects during a commit, the booking still finishes one way or the other.

**A timeout doesn't cost a connection.** By default pgx closes the connection when a context ends. Under load that turns every slow query into a reconnect. The pool is configured to ask Postgres to cancel the query and keep the connection.

**Migrations are embedded and checksummed.** The binary carries its schema. An advisory lock makes it safe for several instances to boot at once.

## Failure behaviour

| Event | Result |
|---|---|
| Postgres is down at boot | Process starts, `/healthz` is 200, `/readyz` is 503 until it returns |
| Pool exhausted | 503 after the acquire timeout, or at once if the queue is full |
| Query too slow | Cancelled at the client deadline, with `statement_timeout` as a backstop |
| Handler panics | Logged with its stack, that request gets a 500, the transaction rolls back |
| SIGTERM | Readiness fails first, then requests in flight finish, then the pool closes |
