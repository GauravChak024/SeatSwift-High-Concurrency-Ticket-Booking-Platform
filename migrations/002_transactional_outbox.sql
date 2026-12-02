-- Transactional outbox and delayed job queue.
--
-- A job is inserted in the same transaction as the change that caused it, so
-- "booking confirmed but the email was never queued" can't happen. A reminder is
-- an ordinary job with a future available_at, so it survives a restart.

CREATE TABLE outbox_jobs (
    id            BIGSERIAL PRIMARY KEY,
    type          VARCHAR(64) NOT NULL,
    payload       JSONB NOT NULL,
    status        VARCHAR(16) NOT NULL DEFAULT 'pending'
                  CHECK (status IN ('pending', 'processing', 'done', 'dead')),
    -- Doubles as a fencing token: a worker may only finish the attempt it claimed.
    attempts      INTEGER NOT NULL DEFAULT 0,
    max_attempts  INTEGER NOT NULL DEFAULT 8,
    available_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    locked_until  TIMESTAMPTZ,
    last_error    TEXT,
    -- Stops one logical job being queued twice, for example on a webhook replay.
    dedupe_key    VARCHAR(255) UNIQUE,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at   TIMESTAMPTZ
);

-- Partial indexes stay small however many finished jobs pile up.
CREATE INDEX idx_outbox_due ON outbox_jobs (available_at, id) WHERE status = 'pending';
CREATE INDEX idx_outbox_stale ON outbox_jobs (locked_until) WHERE status = 'processing';

-- Stripe retries deliveries, and may deliver one event more than once.
CREATE TABLE processed_webhook_events (
    event_id    VARCHAR(255) PRIMARY KEY,
    type        VARCHAR(100) NOT NULL,
    received_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
