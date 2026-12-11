-- +goose Up

-- An account's log backups: each UTC day's logs uploaded as a text file to
-- the account's own S3-compatible bucket (cairn-webapp does the uploads).
CREATE TABLE log_backup_configs (
    account_id        bigint PRIMARY KEY REFERENCES accounts ON DELETE CASCADE,
    active            boolean NOT NULL DEFAULT true,
    endpoint          text NOT NULL,
    region            text NOT NULL DEFAULT 'auto',
    bucket            text NOT NULL,
    access_key_id     text NOT NULL,
    secret_access_key text NOT NULL,
    prefix            text NOT NULL DEFAULT 'cairn/logs/',
    -- The earliest day to upload: the day backups were turned on, or an
    -- earlier one to back up logs already stored.
    first_day         date NOT NULL,
    updated_at        timestamptz NOT NULL DEFAULT now()
);

-- Each day's upload, or attempts at one. A day is uploaded once; later
-- days never replace it.
CREATE TABLE log_backup_days (
    account_id    bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
    day           date NOT NULL,
    object        text,           -- NULL when the day had no logs
    events        bigint,
    bytes         bigint,         -- the compressed file's size
    uploaded_at   timestamptz,    -- NULL until it succeeds
    attempts      int NOT NULL DEFAULT 0,
    attempted_at  timestamptz,
    error         text,
    PRIMARY KEY (account_id, day)
);

-- +goose Down
DROP TABLE log_backup_days;
DROP TABLE log_backup_configs;
