-- +goose Up

-- Settings backups (cairn-webapp, [backup] in the config): one row, shared
-- by every webapp so that only one backs up each interval.
CREATE TABLE backup_status (
    one              boolean PRIMARY KEY DEFAULT true CHECK (one),
    last_attempt_at  timestamptz,
    last_success_at  timestamptz,
    last_object      text,
    last_size        bigint,
    last_error       text,
    last_error_at    timestamptz
);
INSERT INTO backup_status DEFAULT VALUES;

-- +goose Down
DROP TABLE backup_status;
