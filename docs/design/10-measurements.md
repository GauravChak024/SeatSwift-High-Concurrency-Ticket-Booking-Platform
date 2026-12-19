# 10. Measurements

`cmd/loadgen` starts real API processes on a throwaway database, sends a crowd, and then audits the database with SQL. A fast run that fails the audit counts as a failed run.

```bash
make load
```

**Conditions.** One laptop (Intel i9-14900HX, 32 GB), everything in Docker on WSL2, and the load generator on the same machine. Postgres 17 with durable commits, Redis 8, two API processes with 25 connections each. Payments arrive as signed webhooks, so Stripe itself isn't called. Numbers are medians.

These compare designs on one machine. They are not a capacity claim.

## Results

| Scenario | Runs | Requests/s | Reserve p50 | p95 | p99 |
|---|---|---|---|---|---|
| **Flash sale:** 3,000 people, 200 at a time, 300 seats | 7 | 24,372 | 2.8 ms | 19.8 ms | 96.7 ms |
| **All at once:** 3,000 people in the same instant | 5 | 21,301 | 48.7 ms | 260 ms | 336 ms |
| **Bigger crowd:** 20,000 people, 400 at a time | 5 | 58,417 | 3.4 ms | 19.1 ms | 39.7 ms |
| **Real bookings:** 10,000 people over 100 shows | 5 | 7,085 | 20.5 ms | 45.2 ms | 71.4 ms |

| Other | Result |
|---|---|
| Paid bookings per second, in the last row | 2,235, each one a hold and a payment |
| The same for 27 seconds | 1,662 per second, 90,432 seats sold |
| 1,000 people after one seat | 1 winner and 999 refusals, in all 15 runs |
| Seat map reads, 100 connections | 29,000 to 40,000 per second, p99 under 10 ms |
| 5,000 live streams open during a sale | All 1.48 million events delivered, sale at 11,468 requests/s |

**Audit, over all 45 runs, about 1.59 million sale requests and 231,604 seats:** no seat sold twice, no booking without a payment, no wrong amount, no user with two pending checkouts, no transaction left open, no deadlock, no unexpected error.

### How to read them

The first three rows are mostly refusals. One show has 300 seats, so nearly everyone loses, and the system is built to say so quickly. The fourth row is the honest figure for selling things.

The first three also last under two seconds. They measure a burst, which is what a flash sale is.

## What each layer adds

20,000 people for one show, five runs each:

| Layers | Requests/s | p50 | p95 |
|---|---|---|---|
| Postgres only | 13,065 | 28.6 ms | 56.7 ms |
| and Redis | 31,034 | 11.3 ms | 18.8 ms |
| and process memory | 58,417 | 3.4 ms | 19.1 ms |

All three sell every seat exactly once. The upper layers only make refusing cheaper.

## Against my Node.js version

Same machine, same Postgres and Redis, same load generator, two processes each.

| | Node.js | Go, one core each | Go |
|---|---|---|---|
| Flash sale, 3,000 people | 3,220 req/s, p95 108 ms | 17,137 req/s, p95 37 ms | 24,372 req/s, p95 20 ms |
| 20,000 people | 3,293 req/s, p95 197 ms | 34,617 req/s, p95 22 ms | 58,417 req/s, p95 19 ms |
| Paid bookings | 579 per second | 1,628 per second | 2,235 per second |
| Seat map reads | 18,616 per second | 19,903 per second | 40,475 per second |

The middle column matters most. A Node process runs JavaScript on one core, so letting Go use all 32 threads isn't a comparison of designs. Limited to one core each:

- **Refusals are 5 to 10 times faster, and most of that is design.** In the Node version every loser still costs about three database queries. Here they cost none.
- **Bookings are 2.8 times faster.** Five round trips to Postgres and not twelve.
- **Seat map reads are about the same.** That path does little besides fetch a string, and there the language hardly matters.

So this isn't "Go is ten times faster than Node". A good part of it would carry over if the same changes were made there.

## Finding the limit

With a profile running during the real bookings scenario, the API's CPU is mostly idle. Sampling `pg_stat_activity` shows why: most active connections are waiting for Postgres to write its log to disk. Every booking needs two durable commits, and that is the ceiling.

To profile a run yourself:

```bash
bin/loadgen -spawn 2 -db "$TEST_DATABASE_URL" -redis "$TEST_REDIS_ADDR" -only sale -shows 100 -users 10000 -profile .
go tool pprof -http=: bin/seatswift cpu.pprof
```

## Not measured

- More than one machine, or any real network between the parts.
- Anything longer than half a minute.
- Stripe's real API, real cards, or real mail delivery.
- Postgres or Redis crashing, or any failover. There is one of each.
