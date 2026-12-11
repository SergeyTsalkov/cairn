-- Baseline schema, as of before go-live. Later changes go in new migrations.
--
-- An account is a tenant (e.g. a company); everything else belongs to exactly
-- one account, and accounts never see each other's data. Composite foreign
-- keys on (account_id, id) make it impossible to link rows across accounts,
-- e.g. putting one account's system into another's group.

-- +goose Up

-- pg_trgm ships with Postgres and is a trusted extension, so the database
-- owner can install it without being a superuser. It powers search.
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TABLE accounts (
    id          bigserial PRIMARY KEY,
    created_at  timestamptz NOT NULL DEFAULT now(),
    name        text NOT NULL CHECK (name <> '')
);
CREATE UNIQUE INDEX accounts_name_key ON accounts (lower(name));

-- A login is a person. It belongs to one account and can do anything in it.
CREATE TABLE logins (
    id                   bigserial PRIMARY KEY,
    created_at           timestamptz NOT NULL DEFAULT now(),
    account_id           bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    email                text NOT NULL,
    password             text NOT NULL,
    name                 text NOT NULL DEFAULT '',
    -- Viewer preferences: which parts of messages become search links, and
    -- the new-events favicon. Missing keys take their defaults in the app.
    prefs                jsonb NOT NULL DEFAULT '{}',
    -- Session cookies issued before this are rejected; bump it to log out everywhere.
    sessions_valid_after timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX logins_email_key ON logins (lower(email));
CREATE INDEX ON logins (account_id);

-- A group's members are the systems picked for it (group_system) plus every
-- system whose name matches one of its include patterns: shell-style globs
-- (* any run, ? one character), matched case-insensitively. Pattern members
-- are worked out when queried, so a new system joins as soon as it appears.
CREATE TABLE groups (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name        text NOT NULL,
    include     text[] NOT NULL DEFAULT '{}',
    UNIQUE (account_id, name),
    UNIQUE (account_id, id)
);

CREATE TABLE systems (
    id           bigserial PRIMARY KEY,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name         text NOT NULL,
    -- Updated by the receiver at most once a minute per system.
    last_seen_at timestamptz,
    UNIQUE (account_id, name),
    UNIQUE (account_id, id)
);

CREATE TABLE system_ip (
    system_id   bigint NOT NULL REFERENCES systems(id) ON DELETE CASCADE,
    ip          inet NOT NULL,
    PRIMARY KEY (system_id, ip)
);

CREATE TABLE group_system (
    account_id  bigint NOT NULL,
    group_id    bigint NOT NULL,
    system_id   bigint NOT NULL,
    PRIMARY KEY (group_id, system_id),
    FOREIGN KEY (account_id, group_id)  REFERENCES groups  (account_id, id) ON DELETE CASCADE,
    FOREIGN KEY (account_id, system_id) REFERENCES systems (account_id, id) ON DELETE CASCADE
);
CREATE INDEX ON group_system (system_id);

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

-- An intake is a listening port. Ports are global, so (protocol, port) is unique
-- across all accounts.
CREATE TABLE intakes (
    id          bigserial PRIMARY KEY,
    created_at  timestamptz NOT NULL DEFAULT now(),
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    -- New systems seen on this intake are added to this group.
    group_id    bigint,
    name        text NOT NULL,
    protocol    text NOT NULL CHECK (protocol IN ('udp', 'tcp')),
    port        integer NOT NULL CHECK (port BETWEEN 1 AND 65535),
    -- When false, messages from systems the account doesn't already know are dropped.
    auto_add    boolean NOT NULL DEFAULT true,
    -- Logs are kept at least this many months (up to one more, since whole
    -- monthly partitions are dropped).
    keep_months integer NOT NULL DEFAULT 3 CHECK (keep_months BETWEEN 1 AND 120),
    UNIQUE (protocol, port),
    UNIQUE (account_id, id),
    FOREIGN KEY (account_id, group_id) REFERENCES groups (account_id, id)
);
CREATE INDEX ON intakes (account_id);

-- Log filters drop incoming messages before they're stored. Each is a
-- case-sensitive substring or regular expression (RE2), matched against the
-- line as the viewer shows it: "host program: message".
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

-- Log events, partitioned by month of received_at (UTC), and each month split
-- by the intake's keep_months. Expiring data is a DROP TABLE of one
-- (month, keep_months) partition. Partitions are created on demand by the
-- receiver; see internal/partitions.
--
-- There are no foreign keys: the receiver is the only writer and resolves
-- account/intake/system itself, and FK checks would cost on every insert.
-- Deleting an account deletes its events explicitly.
CREATE TABLE syslog_events (
    id              bigserial,
    received_at     timestamptz NOT NULL,
    keep_months     integer NOT NULL,
    account_id      bigint NOT NULL,
    intake_id       bigint NOT NULL,
    system_id       bigint NOT NULL,
    source_ip       inet NOT NULL,
    source_port     integer,
    -- The original message is coalesce(raw_full, raw_header || message):
    -- normally just the part before the parsed message is stored, about a
    -- third of the row. raw_full is set only in the rare case where the
    -- parsed message isn't the tail of the original (see syslog.SplitRaw).
    -- Both are valid UTF-8 with NULs removed.
    raw_header      text NOT NULL,
    raw_full        text,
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

-- The viewer pages newest-first with keyset pagination on (received_at, id),
-- so the indexes include id: a page is then a single index range scan.
CREATE INDEX syslog_events_account_paging_idx ON syslog_events (account_id, received_at, id);
CREATE INDEX syslog_events_system_paging_idx ON syslog_events (system_id, received_at, id);

-- Filtering to severe messages (err and worse) would otherwise walk the whole
-- time range looking for rare rows; small partial indexes over just those
-- rows make it fast. Queries must state the severity as a literal, not a
-- parameter, for the planner to use them (see events.Filter).
CREATE INDEX syslog_events_account_severe_idx ON syslog_events (account_id, received_at, id) WHERE severity <= 3;
CREATE INDEX syslog_events_system_severe_idx ON syslog_events (system_id, received_at, id) WHERE severity <= 3;

-- Trigram indexes let ILIKE '%word%' searches use an index instead of reading
-- every message. The program index is small and lets plain words, which match
-- the message or the program, use both indexes together.
CREATE INDEX syslog_events_message_trgm_idx ON syslog_events USING gin (message gin_trgm_ops);
CREATE INDEX syslog_events_app_name_trgm_idx ON syslog_events USING gin (app_name gin_trgm_ops);

-- +goose Down
-- The pg_trgm extension stays: other things may use it, and it's harmless.
DROP TABLE syslog_events;
DROP TABLE saved_searches;
DROP TABLE intake_filters;
DROP TABLE intakes;
DROP VIEW group_members;
DROP FUNCTION glob_like(text);
DROP TABLE group_system;
DROP TABLE system_ip;
DROP TABLE systems;
DROP TABLE groups;
DROP TABLE logins;
DROP TABLE accounts;
