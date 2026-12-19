# 8. Overload and failure

The rule throughout: **nothing waits without a limit, and nothing retries without a reason to think it will help.**

## Where the limits are

| What | Limit | Past it |
|---|---|---|
| A whole request | 10 s | 503 |
| Waiting for a database connection | 2 s, and 2,000 callers | 503 with `Retry-After` |
| One query or transaction | 8 s in Go, 15 s in Postgres | Cancelled, 503 |
| One Redis command | 250 ms | Carry on without Redis |
| One Stripe call, with retries | 8 s | 502, and the breaker opens after five |
| One background job | 30 s | Retried later |
| Password hashing | Half the cores | Queues, inside the request deadline |
| Live streams | 10,000 per instance, 64 events behind | Browser polls or reconnects |

### Why turn anyone away?

When more work arrives than can be done, a queue only hides it. Everyone waits longer, the ones at the back time out, and the server has done work nobody is waiting for. Then they all retry. Refusing early costs microseconds and keeps the rest fast.

A 503 is also a message. It tells browsers, load balancers and Stripe to come back, where a 500 says something is broken.

## A third layer, because it measured well

On top of Redis and Postgres, each process remembers for half a second which seats it has just seen taken. In a sale everyone wants the same seats, so the same refusal is needed again and again.

Median of five runs, 20,000 customers for one 300-seat show, two instances, on one laptop:

| Layers | Requests/s | p50 | p95 |
|---|---|---|---|
| Postgres only | 13,065 | 28.6 ms | 56.7 ms |
| Postgres and Redis | 31,034 | 11.3 ms | 18.8 ms |
| Postgres, Redis and memory | 58,417 | 3.4 ms | 19.1 ms |

The risk is refusing a seat that has just come free. A release clears the memory on every instance through the same broadcast that updates browsers, and if that message is lost, the half second is the limit.

Most of these requests are refusals, because one show sells out almost at once. The rate for real bookings is far lower. [Measurements](10-measurements.md) has both.

## Something that didn't help

Profiling real bookings showed the API's CPU mostly idle and Postgres waiting to flush its log. One of those flushes was for recording a webhook ID, which could be lost harmlessly. Making that commit asynchronous looked like an easy win. Over five runs the median didn't move, so the change was dropped.

## Breaking it on purpose

`test/chaos` starts the real binary as separate processes and kills them with SIGKILL. To hit an exact moment, a test takes a row lock the server needs and waits until Postgres reports the server stuck behind it. At that point its transaction is half done.

Outages come from a TCP proxy. *Cut* drops connections, like a crash. *Hang* keeps them open and passes nothing, like a network partition, and finds different bugs.

| Scenario | Result |
|---|---|
| Killed inside a reservation | Nothing saved, and the seats go back on sale within seconds |
| Killed while settling a payment | Nothing saved, and Stripe's retry confirms it once |
| One of two instances killed during a sale | 77 to 98 of 200 customers cut off. All got an answer by retrying, and nobody lost a seat they were promised |
| Worker killed while sending an email | Another worker sends it |
| One of three workers killed with 60 jobs queued | Every customer gets their email |
| SIGTERM with a request in flight and a stream open | The request finishes, the stream closes, the process exits cleanly |
| Postgres cut or hung | 503 in bounded time, recovery without a restart |
| Redis cut or hung, with 40 people after one seat | Sales continue, one winner |
| Pool full | 57 waiting requests turned away in under 2 s, and the ones being served finish |

### What these don't show

Postgres and Redis were disconnected, not crashed, so their own recovery isn't tested. There is one of each and no failover.
