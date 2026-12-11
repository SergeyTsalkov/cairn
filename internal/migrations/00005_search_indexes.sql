-- Trigram indexes let ILIKE '%word%' searches use an index instead of reading
-- every message. pg_trgm ships with Postgres and is a trusted extension, so
-- the database owner can install it without being a superuser.
--
-- The program index is small and lets plain words, which match the message or
-- the program, use both indexes together.

-- +goose Up
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE INDEX syslog_events_message_trgm_idx ON syslog_events USING gin (message gin_trgm_ops);
CREATE INDEX syslog_events_app_name_trgm_idx ON syslog_events USING gin (app_name gin_trgm_ops);

-- +goose Down
DROP INDEX syslog_events_app_name_trgm_idx;
DROP INDEX syslog_events_message_trgm_idx;
-- The extension stays: other things may use it, and it's harmless.
