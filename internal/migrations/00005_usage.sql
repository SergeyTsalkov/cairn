-- +goose Up

-- Logs stored per system per hour, kept by the receiver with each batch it
-- stores, for the usage page. bytes is the size of the messages as received.
-- No foreign key on system_id: a deleted system's past usage still counts
-- toward its account's totals. Rows older than 13 months are deleted.
CREATE TABLE usage_hourly (
    account_id  bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
    hour        timestamptz NOT NULL,
    system_id   bigint NOT NULL,
    events      bigint NOT NULL,
    bytes       bigint NOT NULL,
    PRIMARY KEY (account_id, hour, system_id)
);

-- +goose Down
DROP TABLE usage_hourly;
