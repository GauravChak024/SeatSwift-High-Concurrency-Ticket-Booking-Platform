-- Workers run in their own process, which can be on different code from the API.
-- Each run records the commit it came from.

ALTER TABLE worker_runs
    ADD COLUMN build_commit   VARCHAR(64),
    ADD COLUMN build_modified BOOLEAN NOT NULL DEFAULT false;
