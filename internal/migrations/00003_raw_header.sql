-- Store only the part of the original message before the parsed message,
-- instead of the whole original, roughly a third of each row's size. The
-- original message is:
--
--     coalesce(raw_full, raw_header || message)
--
-- raw_full is only set in the rare case where the parsed message isn't the
-- tail of the original (see syslog.SplitRaw).

-- +goose Up
ALTER TABLE syslog_events ADD COLUMN raw_header text, ADD COLUMN raw_full text;
UPDATE syslog_events SET
    raw_header = CASE WHEN right(raw, length(message)) = message
                      THEN left(raw, length(raw) - length(message)) ELSE '' END,
    raw_full   = CASE WHEN right(raw, length(message)) = message
                      THEN NULL ELSE raw END;
ALTER TABLE syslog_events ALTER COLUMN raw_header SET NOT NULL;
ALTER TABLE syslog_events DROP COLUMN raw;

-- +goose Down
ALTER TABLE syslog_events ADD COLUMN raw text;
UPDATE syslog_events SET raw = coalesce(raw_full, raw_header || message);
ALTER TABLE syslog_events ALTER COLUMN raw SET NOT NULL;
ALTER TABLE syslog_events DROP COLUMN raw_header, DROP COLUMN raw_full;
