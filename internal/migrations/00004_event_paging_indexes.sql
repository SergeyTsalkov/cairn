-- The viewer pages newest-first with keyset pagination on (received_at, id),
-- so the indexes include id: a page is then a single index range scan.
--
-- Filtering to severe messages (err and worse) would otherwise walk the whole
-- time range looking for rare rows; small partial indexes over just those
-- rows make it fast. Queries must state the severity as a literal, not a
-- parameter, for the planner to use them (see events.Filter).

-- +goose Up
DROP INDEX syslog_events_account_id_received_at_idx;
DROP INDEX syslog_events_system_id_received_at_idx;
CREATE INDEX syslog_events_account_paging_idx ON syslog_events (account_id, received_at, id);
CREATE INDEX syslog_events_system_paging_idx ON syslog_events (system_id, received_at, id);
CREATE INDEX syslog_events_account_severe_idx ON syslog_events (account_id, received_at, id) WHERE severity <= 3;
CREATE INDEX syslog_events_system_severe_idx ON syslog_events (system_id, received_at, id) WHERE severity <= 3;

-- +goose Down
DROP INDEX syslog_events_account_severe_idx;
DROP INDEX syslog_events_system_severe_idx;
DROP INDEX syslog_events_account_paging_idx;
DROP INDEX syslog_events_system_paging_idx;
CREATE INDEX ON syslog_events (account_id, received_at);
CREATE INDEX ON syslog_events (system_id, received_at);
