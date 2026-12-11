-- Alerts: a saved search checked on a schedule, posting to a webhook when it
-- finds at least N new matches, or none at all.

-- +goose Up
CREATE TABLE alerts (
    id            bigserial PRIMARY KEY,
    created_at    timestamptz NOT NULL DEFAULT now(),
    account_id    bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    search_id     bigint NOT NULL,
    -- How often it's checked: 1, 10, 60 or 1440 minutes.
    every_minutes integer NOT NULL CHECK (every_minutes IN (1, 10, 60, 1440)),
    -- 'at_least': fire when at least threshold new events match.
    -- 'none': fire when no new events match.
    trigger       text NOT NULL CHECK (trigger IN ('at_least', 'none')),
    threshold     integer NOT NULL DEFAULT 1 CHECK (threshold BETWEEN 1 AND 1000000),
    -- Timestamps in the webhook's payload use this zone.
    timezone      text NOT NULL DEFAULT 'UTC',
    url           text NOT NULL CHECK (url ~* '^https?://'),
    -- Send counts only, without the matching messages.
    hide_messages boolean NOT NULL DEFAULT false,
    -- A custom request body with {{placeholders}}; empty sends the standard
    -- JSON. body_format sets the Content-Type and how values are escaped.
    body          text NOT NULL DEFAULT '',
    body_format   text NOT NULL DEFAULT 'json' CHECK (body_format IN ('json', 'form', 'text')),
    -- Extra request headers, one "Name: value" per line.
    headers       text NOT NULL DEFAULT '',
    -- Post each match separately (up to 10 per check) rather than one post per check.
    per_match     boolean NOT NULL DEFAULT false,
    active        boolean NOT NULL DEFAULT true,

    -- Where checking has got to: events with ids above last_event_id are new.
    -- NULL until the first check, which only notes where to start. checked_at
    -- is when that was.
    last_event_id bigint,
    checked_at    timestamptz,
    next_check_at timestamptz NOT NULL DEFAULT now(),
    -- Delivery: the last successful post, and the latest problem (cleared by
    -- a success). A failed post is retried with the same events next time.
    last_sent_at  timestamptz,
    last_error    text NOT NULL DEFAULT '',
    failures      integer NOT NULL DEFAULT 0,
    -- A "no new matches" alert has posted about the current quiet spell, and
    -- stays silent until a check finds matches again.
    quiet_sent    boolean NOT NULL DEFAULT false,

    UNIQUE (account_id, id),
    -- Deleting a saved search deletes its alerts.
    FOREIGN KEY (account_id, search_id) REFERENCES saved_searches (account_id, id) ON DELETE CASCADE
);
CREATE INDEX ON alerts (account_id);
CREATE INDEX ON alerts (search_id);
CREATE INDEX alerts_due_idx ON alerts (next_check_at) WHERE active;

-- +goose Down
DROP TABLE alerts;
