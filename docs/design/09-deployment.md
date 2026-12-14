# 9. Deployment and the frontend

```mermaid
flowchart LR
    B[Browser] --> N[nginx<br/>pages, gzip, CSP]
    S[Stripe] --> N
    N -->|least connections| A1[api-1]
    N --> A2[api-2]
    A1 & A2 --> R[(Redis)]
    A1 & A2 --> P[(Postgres)]
    W[worker] --> P
    W --> R
    W --> S
    M[Prometheus] -.-> A1 & A2 & W
```

`docker-compose.prod.yml` runs all of it. Only nginx has a public port.

## Decisions

**One image, several roles.** `api`, `worker`, `migrate`, `seed` and `healthcheck` are subcommands of one binary. They can't drift apart, and the schema a version needs is inside it.

**A distroless image.** It holds a static binary and certificates: 46 MB, no shell, no package manager. With no `curl` in there, the binary checks its own health.

**Containers get nothing they don't need.** Not root, read-only file system, no capabilities.

**Migrations run as a step of their own.** The API waits for that container to finish. An advisory lock would keep it safe at boot too, but a failed migration should stop a release and not restart in a loop.

**Two named instances and not a replica count.** It makes the interesting cases easy to try, such as `docker kill seatswift-api-1-1` during a sale.

## nginx

- **Least connections.** Requests take very different times here. Round robin keeps handing new work to an instance that is already behind.
- **Only safe requests are retried.** If an instance dies, a `GET` is tried on the other one. A `POST` isn't, because it may have been carried out. Clients retry those themselves with an idempotency key.
- **Health and metrics are not exposed.** They are for the private network.
- **No buffering for streams.** Otherwise nginx collects events and delivers them in lumps.

### The ETag that never matched

nginx compresses the seat map from 30 KB to 4 KB. When it does, it marks the ETag as weak, so `"abc"` becomes `W/"abc"`. The browser sends that back, and an exact comparison with `"abc"` never matches. Every check then downloads the whole map again, and nothing looks broken. It only shows when testing through nginx. `If-None-Match` is meant to be compared weakly, and now it is.

## Frontend

The pages come from my Node.js version and call the same API. What did change:

- Everything is one origin, so there is no API address in the code and no CORS in production.
- Inline scripts and `onclick` handlers moved into files, so the Content-Security-Policy no longer allows inline scripts. If someone got markup into a page, it couldn't run.

## Monitoring

`--profile monitoring` adds Prometheus and a Grafana dashboard. The alerts are about what a customer would notice, with one exception: `db_pool_queued`. Requests start queueing for a connection well before anything times out, so it is the early warning.

## Going further than one machine

| Part | Next step |
|---|---|
| API | Already stateless. More instances, as long as their pools together stay under what Postgres allows. After that, PgBouncer |
| Postgres | A replica for seat maps and history, then partition bookings by month |
| Redis | Each show's keys share a hash tag, so Cluster works without changes |
| Workers | More processes. `SKIP LOCKED` already divides the work |
| One enormous sale | A waiting room in front, which admits people at the rate the booking path can serve |
