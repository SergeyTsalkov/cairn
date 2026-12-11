-- Baseline schema. An account is a tenant (e.g. a company); everything else
-- belongs to exactly one account, and accounts never see each other's data.
-- Composite foreign keys on (account_id, id) make it impossible to link rows
-- across accounts, e.g. putting one account's system into another's group.
--
-- syslog_events is added with the receiver rewrite (monthly partitions).

-- +goose Up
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
    -- Session cookies issued before this are rejected; bump it to log out everywhere.
    sessions_valid_after timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX logins_email_key ON logins (lower(email));
CREATE INDEX ON logins (account_id);

CREATE TABLE groups (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name        text NOT NULL,
    UNIQUE (account_id, name),
    UNIQUE (account_id, id)
);

CREATE TABLE systems (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name        text NOT NULL,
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
    FOREIGN KEY (account_id, group_id) REFERENCES groups (account_id, id)
);
CREATE INDEX ON intakes (account_id);

-- +goose Down
DROP TABLE intakes;
DROP TABLE group_system;
DROP TABLE system_ip;
DROP TABLE systems;
DROP TABLE groups;
DROP TABLE logins;
DROP TABLE accounts;
