-- +goose Up
-- The Watch page: each login picks saved searches to watch, and the page
-- shows their matches together. An event matching a watched search is new
-- if its id is above seen_upto, and hidden if at or below dismissed_upto
-- ("Dismiss all") or dismissed on its own (watch_dismissed). seen_upto starts
-- at the newest event when the search is added, so its past matches don't
-- count as new.
CREATE TABLE watched_searches (
    login_id       bigint NOT NULL REFERENCES logins(id) ON DELETE CASCADE,
    account_id     bigint NOT NULL,
    search_id      bigint NOT NULL,
    seen_upto      bigint NOT NULL,
    dismissed_upto bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (login_id, search_id),
    -- Deleting a saved search takes it off every Watch page.
    FOREIGN KEY (account_id, search_id) REFERENCES saved_searches (account_id, id) ON DELETE CASCADE
);
CREATE INDEX ON watched_searches (account_id, search_id);

-- Events dismissed one at a time from a login's Watch page. received_at
-- lets rows be dropped once older than any Watch page looks back.
CREATE TABLE watch_dismissed (
    login_id    bigint NOT NULL REFERENCES logins(id) ON DELETE CASCADE,
    event_id    bigint NOT NULL,
    received_at timestamptz NOT NULL,
    PRIMARY KEY (login_id, event_id)
);

-- +goose Down
DROP TABLE watch_dismissed;
DROP TABLE watched_searches;
