-- Milestone 7: groups with name patterns, saved searches, intake log filters,
-- and per-login profile and viewer preferences.

-- +goose Up

-- A group's members are the systems picked for it (group_system) plus every
-- system whose name matches one of its include patterns: shell-style globs
-- (* any run, ? one character), matched case-insensitively. Pattern members
-- are worked out when queried, so a new system joins as soon as it appears.
ALTER TABLE groups ADD COLUMN include text[] NOT NULL DEFAULT '{}';

-- glob_like turns a glob into an ILIKE pattern.
CREATE FUNCTION glob_like(glob text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
RETURN replace(replace(replace(replace(replace(glob, '\', '\\'), '%', '\%'), '_', '\_'), '*', '%'), '?', '_');

CREATE VIEW group_members AS
    SELECT account_id, group_id, system_id FROM group_system
    UNION
    SELECT g.account_id, g.id, s.id
      FROM groups g
      JOIN systems s ON s.account_id = g.account_id
     WHERE g.include <> '{}'
       AND EXISTS (SELECT FROM unnest(g.include) p WHERE s.name ILIKE glob_like(p));

-- A saved search is a named query, optionally limited to one group (NULL: all
-- systems). Alerts will run them.
CREATE TABLE saved_searches (
    id           bigserial PRIMARY KEY,
    created_at   timestamptz NOT NULL DEFAULT now(),
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    group_id     bigint,
    name         text NOT NULL CHECK (name <> ''),
    query        text NOT NULL,
    on_dashboard boolean NOT NULL DEFAULT true,
    UNIQUE (account_id, id),
    -- Deleting a group moves its searches to all systems first (in the app),
    -- so they aren't lost; this only guards against cross-account links.
    FOREIGN KEY (account_id, group_id) REFERENCES groups (account_id, id)
);
CREATE INDEX ON saved_searches (account_id);
CREATE INDEX ON saved_searches (group_id);

-- Log filters drop incoming messages before they're stored. Each is a
-- case-sensitive substring or regular expression (RE2), matched against the
-- line as the viewer shows it: "host program: message".
ALTER TABLE intakes ADD UNIQUE (account_id, id);
CREATE TABLE intake_filters (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL,
    intake_id   bigint NOT NULL,
    position    integer NOT NULL,
    pattern     text NOT NULL CHECK (pattern <> ''),
    is_regex    boolean NOT NULL DEFAULT false,
    description text NOT NULL DEFAULT '',
    active      boolean NOT NULL DEFAULT true,
    FOREIGN KEY (account_id, intake_id) REFERENCES intakes (account_id, id) ON DELETE CASCADE
);
CREATE INDEX ON intake_filters (intake_id, position);

ALTER TABLE logins
    ADD COLUMN name text NOT NULL DEFAULT '',
    -- Viewer preferences: which parts of messages become search links, and
    -- the new-events favicon. Missing keys take their defaults in the app.
    ADD COLUMN prefs jsonb NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE logins DROP COLUMN name, DROP COLUMN prefs;
DROP TABLE intake_filters;
ALTER TABLE intakes DROP CONSTRAINT intakes_account_id_id_key;
DROP TABLE saved_searches;
DROP VIEW group_members;
DROP FUNCTION glob_like(text);
ALTER TABLE groups DROP COLUMN include;
