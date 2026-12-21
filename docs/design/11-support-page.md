# 11. The support page

`/support` answers the first questions anyone asks when something looks wrong: is it up, what is broken, and which code is this? It is read-only and refreshes every 15 seconds.

| Section | Shows |
|---|---|
| Headline | Working, degraded or down, with each problem in a sentence |
| Running code | Commit, build time, tag, newest migration |
| Services | Postgres, Redis, live updates, Stripe, email and TMDb |
| Background workers | Schedule, when each last started, how long it ran, whether it succeeded and what it did, when it runs next |
| Job queue | For each kind of job: last done, waiting, running, retrying, given up |
| API servers | How many copies of the API answered, the commit each one runs, and whether each reaches Postgres and Redis. A copy that is down is missing rather than shown as down |

It complements Prometheus and doesn't replace it. Metrics show how things changed over time, for whoever runs the system. This shows how things are now, to anyone.

It replaced the admin overview and job summary endpoints, which reported the same health to admins only. Two answers to "is it healthy?" would sooner or later disagree.

## It needs no login, so it is careful

A status page is wanted most when something is broken, and that may be logging in. So both endpoints behind it are public, and they leave out anything that would help an attacker:

- A failed run is reported without its error text, which can name servers and customers. A signed-in admin sees the text, because the page then asks `/api/admin/workers` as well.
- Instances have an ID and not a host name. The same ID is in their startup log.
- The answer is reused for 5 seconds. It takes a scan of the job table, and a crowd of visitors mustn't become a crowd of scans.

## Checking without causing trouble

**Stripe is not called.** The page reports what the circuit breaker has seen from real calls. A probe on each view would let strangers spend our request allowance.

**The mail server gets a connection at most once a minute,** and nothing is sent.

**Every check has a deadline, and none of them can fail the page.** With Postgres down it still answers, and says what it can't know.

## Workers report for themselves

After each run a worker writes a row: when, how long, what happened, and from which commit. That works across processes, and silence means something too. A worker that hasn't reported for three intervals is shown as not reporting, which is how a dead worker process becomes visible.

There is no cron. Each task waits a fixed time after its last run, with a little randomness so instances started together drift apart. Maintenance runs under an advisory lock, so only one instance does it.

## Which code is this?

- **The commit isn't typed in by anyone.** The Docker build reads it from the repository, and a plain `go build` records it by itself. A version number kept by hand is wrong sooner or later.
- **Uncommitted changes are reported.** Otherwise the page would name a commit that isn't quite what is running, which is worse than naming none.
- **It asks several times.** nginx picks a different instance each time, so two instances on different code show up as a warning. The workers' commit is compared too.

`seatswift version` prints the same from the command line, which helps when all you have is an image.
