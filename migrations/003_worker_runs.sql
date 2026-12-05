-- What each background task last did. Kept in Postgres, so any API instance can
-- report on workers running in other processes.

CREATE TABLE worker_runs (
    name             VARCHAR(64) PRIMARY KEY,
    instance         VARCHAR(128) NOT NULL,
    interval_seconds INTEGER NOT NULL,
    last_started_at  TIMESTAMPTZ,
    last_finished_at TIMESTAMPTZ,
    last_success_at  TIMESTAMPTZ,
    last_failure_at  TIMESTAMPTZ,
    last_duration_ms INTEGER,
    last_error       TEXT,
    last_result      JSONB,
    run_count        BIGINT NOT NULL DEFAULT 0,
    failure_count    BIGINT NOT NULL DEFAULT 0
);
