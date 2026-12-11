-- +goose Up

-- Requests to delete a system's logs ("Delete System Logs"), or the system
-- and its logs ("Delete System"). The webapp works through them in small
-- batches, resuming after a restart. Finished requests are kept as a record.
CREATE TABLE deletions (
    id             bigserial PRIMARY KEY,
    account_id     bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
    -- No foreign key: with remove_system, the system is already gone.
    system_id      bigint NOT NULL,
    system_name    text NOT NULL,
    remove_system  boolean NOT NULL,
    requested_by   text NOT NULL,
    requested_at   timestamptz NOT NULL DEFAULT now(),
    -- Roughly how many events there were to delete, for showing progress.
    estimated      bigint NOT NULL DEFAULT 0,
    deleted        bigint NOT NULL DEFAULT 0,
    -- When to work on it next: later while a Delete System waits out the
    -- receiver, so other requests go first.
    next_step_at   timestamptz NOT NULL DEFAULT now(),
    finished_at    timestamptz
);
-- One unfinished request per system.
CREATE UNIQUE INDEX deletions_pending_idx ON deletions (system_id) WHERE finished_at IS NULL;
CREATE INDEX ON deletions (account_id);

-- +goose Down
DROP TABLE deletions;
