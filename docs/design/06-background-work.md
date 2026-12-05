# 6. Background work

Emails, reminders, refunds and cancelled payments all happen after the customer has their answer. None of them may be lost, and most of them must not happen twice.

## The outbox

Sending an email after a commit has a gap: the process can die in between, and the customer has a booking with no ticket. Sending it before the commit is worse. So the job is a row, written in the same transaction as the booking. Either both exist or neither does.

Workers then claim rows with `FOR UPDATE SKIP LOCKED`, which lets any number of them take different jobs without waiting for each other.

### Why not Kafka, or a Redis queue?

Both need a way to write to two systems at once, which is the problem the outbox solves. An outbox would still be needed in front of them. At this volume Postgres is the queue, and there is one thing less to run. If other services needed these events, the outbox is where a relay to Kafka would read from.

### Why not `LISTEN/NOTIFY` to wake workers?

A commit that sends a notification takes a lock shared by the whole database, so commits queue behind each other. That would put a bottleneck in the middle of a sale to save up to a second on an email. Instead, a commit in the same process nudges its worker over a channel, and other processes find the job on their next poll.

## The worker pool

```mermaid
flowchart LR
    D[Dispatcher] -->|claims as many as are idle| P[(outbox_jobs)]
    D -->|channel| W1[Worker]
    D -->|channel| W2[Worker]
    D -->|channel| W3[Worker]
    W1 -->|idle again| D
    W2 -->|idle again| D
    W3 -->|idle again| D
```

One goroutine claims and a fixed number work. The dispatcher only claims as many jobs as there are idle workers. A job claimed any earlier would sit in memory with its lease running down, where no other instance can get at it.

## Leases and fencing

A claimed job is leased for a minute. If the worker dies, the lease runs out and another worker takes over.

But a worker can also be *slow* rather than dead. It wakes up after its lease has gone, and marks the job done or failed on top of whoever has it now. So each claim raises `attempts`, and finishing a job requires the number to still match. This is a fencing token, and it only works if the number never goes down. That's why an admin's retry raises `max_attempts` instead of setting `attempts` back to zero.

The configuration refuses to start unless the lease outlasts the job timeout.

## Delivery is at least once

No queue can promise exactly once across two systems. If a worker dies after Stripe refunds but before that is written down, the job runs again. What makes that safe is on the receiving side: the refund carries an idempotency key, so Stripe answers with the refund it already made. An email could, rarely, arrive twice. That beats not arriving.

## Shutting down

1. Stop claiming.
2. Let running jobs finish, for up to 10 seconds. Cutting off an SMTP conversation halfway sends the email again later.
3. Cancel whatever is left. It goes back to the queue with its error recorded.
4. Close the pool.

Job contexts come from `context.WithoutCancel`, so the signal that stops the dispatcher doesn't reach the jobs.

## A pool of their own

Workers use separate database connections. During a sale the API's pool is full, and if refunds and expiry shared it, the seats people abandon would stop coming back exactly when they're wanted most.

## The gate

Check-in locks the reservation row, so two gates scanning one code at the same moment take turns. The second sees seats that are already used. A group can arrive in parts, one seat at a time.
