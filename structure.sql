CREATE TABLE accounts (
    id          bigserial PRIMARY KEY,
    created_at  timestamptz NOT NULL DEFAULT now(),
    email       text NOT NULL UNIQUE,
    password    text NOT NULL
);

CREATE TABLE groups (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id),
    name        text NOT NULL,
    UNIQUE (account_id, name)
);

CREATE TABLE systems (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id),
    name        text NOT NULL,
    UNIQUE (account_id, name)
);

CREATE TABLE system_ip (
    id          bigserial PRIMARY KEY,
    system_id   bigint NOT NULL REFERENCES systems(id),
    ip          inet NOT NULL,
    UNIQUE (system_id, ip)
);

CREATE TABLE group_system (
    id          bigserial PRIMARY KEY,
    group_id    bigint NOT NULL REFERENCES groups(id),
    system_id   bigint NOT NULL REFERENCES systems(id),
    UNIQUE (group_id, system_id)
);

CREATE TABLE intakes (
    id          bigserial PRIMARY KEY,
    created_at  timestamptz NOT NULL DEFAULT now(),
    account_id  bigint NOT NULL REFERENCES accounts(id),
    group_id    bigint REFERENCES groups(id),
    name        text NOT NULL,
    protocol    text NOT NULL,
    port        integer NOT NULL,
    auto_add    boolean NOT NULL DEFAULT true,
    UNIQUE (protocol, port)
);

CREATE TABLE syslog_events (
    id              bigserial PRIMARY KEY,
    received_at     timestamptz NOT NULL DEFAULT now(),

    -- intake routing
    account_id      bigint NOT NULL REFERENCES accounts(id),
    system          text,

    -- transport metadata
    source_ip       inet NOT NULL,
    source_port     integer,
    transport       text NOT NULL DEFAULT 'udp',

    -- raw payload
    raw_message     text NOT NULL,

    -- parsed syslog fields
    pri             integer,
    facility        integer,
    severity        integer,
    syslog_version  integer,

    event_time      timestamptz,
    hostname        text,
    app_name        text,
    procid          text,
    msgid           text,
    structured_data jsonb,
    message         text
);

CREATE INDEX ON syslog_events (account_id, system);
