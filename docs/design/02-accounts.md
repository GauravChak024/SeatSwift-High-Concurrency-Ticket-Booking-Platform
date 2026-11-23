# 2. Redis, accounts and sessions

## Redis is an accelerator

Nothing that must be correct depends on Redis. It holds rate-limit counters and one-time codes now, and caches, seat holds and live updates later. Postgres alone can run the business, only slower. One-time codes are the single exception: they exist only in Redis, so signup answers 503 while it is down.

Every command goes through `redisx.Client`, which adds two things:

1. **A deadline** of 250 ms, covering the wait for a connection as well as the command.
2. **A circuit breaker.** After five failures in a row, Redis is skipped for three seconds. Then one request tests it while the rest carry on without it.

The deadline matters more than it looks. A crashed server refuses connections, which is quick. A partitioned server says nothing, and without a deadline every request would wait on it.

### Breaker details

States are closed, open and half-open. Two cases are easy to get wrong:

- A slow call that started before the breaker opened can finish after it has closed again. Counting it would reopen the breaker over an outage that is already finished. Each state change bumps a generation number, and results from an older generation are dropped.
- A caller that hangs up says nothing about Redis, so a cancelled call counts as neither success nor failure.

The tests use `testing/synctest`, which runs goroutines on a fake clock. Cooldowns are exact and take no real time.

## Sessions

A JWT alone can't be revoked. The usual fixes are short tokens with refresh tokens, or a server-side check. This uses a check: each token carries the user's `token_version`, and raising that number in the database ends every session at once.

That would cost one query per request, so the answer is cached in process for two seconds. When a session ends, the instance that handled it drops its entry and publishes a message so the others do too. If Redis is down the message is lost, and the two-second TTL is the worst case.

| Option | Why not |
|---|---|
| Trust the JWT until it expires | Logout and password reset would do nothing for up to 7 days |
| Sessions in Redis | A Redis outage would log everyone out |
| Query Postgres every time | Correct, but adds a query to every request of a flash sale |

## Passwords

bcrypt at cost 12 uses a full core for around 200 ms, on purpose. Goroutines make it easy to start a thousand of those at once, and then a burst of logins slows down every booking on the machine. A buffered channel works as a semaphore and limits hashing to half the cores.

Login also compares against a dummy hash when the account doesn't exist. Otherwise a fast 401 would reveal which addresses are registered.

## One-time codes

- Bound to a purpose, so a signup code can't reset a password.
- Stored as an HMAC, so reading Redis doesn't reveal live codes. The HMAC key is derived from the signing secret rather than being the secret itself, so one key never does two jobs.
- Checked by one Lua script. With a separate read and increment, twenty parallel guesses would all count as the first.

## Rate limiting

A sliding window estimated from two fixed windows. It costs two counters per client, and unlike a fixed window it doesn't allow double the limit across a boundary. Login attempts are counted first and refunded on success. Checking first and counting later would let a parallel burst through.

Requests that send an email (a signup code, a password reset code, an email change) are counted whether they work or not. There the success is what costs something: refunding it would let one client make this server mail a thousand strangers and use up its daily sending quota.
