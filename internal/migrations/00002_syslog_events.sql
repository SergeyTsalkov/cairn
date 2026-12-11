-- Log events, partitioned by month of received_at (UTC), and each month split
-- by the intake's keep_months. Expiring data is a DROP TABLE of one
-- (month, keep_months) partition. Partitions are created on demand by the
-- receiver; see internal/partitions.
--
-- There are no foreign keys: the receiver is the only writer and resolves
-- account/intake/system itself, and FK checks would cost on every insert.
-- Deleting an account deletes its events explicitly.

-- +goose Up
CREATE TABLE syslog_events (
    id              bigserial,
    received_at     timestamptz NOT NULL,
    keep_months     integer NOT NULL,
    account_id      bigint NOT NULL,
    intake_id       bigint NOT NULL,
    system_id       bigint NOT NULL,
    source_ip       inet NOT NULL,
    source_port     integer,
    -- The message exactly as received (made valid UTF-8, NULs removed).
    raw             text NOT NULL,
    facility        smallint NOT NULL,
    severity        smallint NOT NULL,
    -- 1 = RFC 5424; 0 = RFC 3164 or another legacy format.
    syslog_version  smallint NOT NULL,
    -- The sender's claimed timestamp; received_at is ours.
    event_time      timestamptz,
    hostname        text,
    app_name        text,
    procid          text,
    msgid           text,
    -- RFC 5424 structured data as {"sd-id": {"param": "value"}}.
    structured_data jsonb,
    message         text NOT NULL
) PARTITION BY RANGE (received_at);

CREATE INDEX ON syslog_events (account_id, received_at);
CREATE INDEX ON syslog_events (system_id, received_at);

-- Updated by the receiver at most once a minute per system.
ALTER TABLE systems ADD COLUMN last_seen_at timestamptz;

-- +goose Down
ALTER TABLE systems DROP COLUMN last_seen_at;
DROP TABLE syslog_events;
