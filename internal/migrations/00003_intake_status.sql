-- +goose Up

-- What the receiver last reported about each intake: whether it's
-- listening, and if not, why. The receiver reports every few minutes, so an
-- old reported_at means it isn't running.
CREATE TABLE intake_status (
    intake_id   bigint PRIMARY KEY REFERENCES intakes ON DELETE CASCADE,
    listening   boolean NOT NULL,
    error       text NOT NULL DEFAULT '',
    reported_at timestamptz NOT NULL
);

-- +goose Down
DROP TABLE intake_status;
