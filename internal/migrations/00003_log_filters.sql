-- +goose Up
-- Log filters drop incoming messages before they're stored. They belong to
-- the account, and apply to all its intakes (including later ones) or to the
-- ones listed in log_filter_intakes. With all_intakes off and none listed
-- (say, the intake was deleted), a filter applies to nothing.
-- Each is a wildcard pattern (* and ?, with \ to escape them) or a regular
-- expression (RE2), case-insensitive, matched anywhere in the line as the
-- viewer shows it: "host program: message".
CREATE TABLE log_filters (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    position    integer NOT NULL,
    pattern     text NOT NULL CHECK (pattern <> ''),
    is_regex    boolean NOT NULL DEFAULT false,
    description text NOT NULL DEFAULT '',
    active      boolean NOT NULL DEFAULT true,
    all_intakes boolean NOT NULL DEFAULT true,
    UNIQUE (account_id, id)
);

CREATE TABLE log_filter_intakes (
    account_id bigint NOT NULL,
    filter_id  bigint NOT NULL,
    intake_id  bigint NOT NULL,
    PRIMARY KEY (filter_id, intake_id),
    FOREIGN KEY (account_id, filter_id) REFERENCES log_filters (account_id, id) ON DELETE CASCADE,
    FOREIGN KEY (account_id, intake_id) REFERENCES intakes (account_id, id) ON DELETE CASCADE
);
CREATE INDEX ON log_filter_intakes (account_id, intake_id);

-- The same filter on several intakes becomes one filter.
INSERT INTO log_filters (account_id, position, pattern, is_regex, description, active, all_intakes)
SELECT account_id, row_number() OVER (PARTITION BY account_id ORDER BY min(id)) - 1,
       pattern, is_regex, max(description), active, false
  FROM intake_filters GROUP BY account_id, pattern, is_regex, active;

INSERT INTO log_filter_intakes (account_id, filter_id, intake_id)
SELECT DISTINCT o.account_id, f.id, o.intake_id
  FROM intake_filters o JOIN log_filters f USING (account_id, pattern, is_regex, active);

-- Plain strings become wildcards: escape what's now special.
UPDATE log_filters SET pattern = regexp_replace(pattern, '([\\*?])', '\\\1', 'g') WHERE NOT is_regex;

DROP TABLE intake_filters;

-- +goose Down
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
-- Wildcards become plain strings again, so ones using * or ? stop matching.
INSERT INTO intake_filters (account_id, intake_id, position, pattern, is_regex, description, active)
SELECT f.account_id, i.id, f.position,
       CASE WHEN f.is_regex THEN f.pattern ELSE regexp_replace(f.pattern, '\\([\\*?])', '\1', 'g') END,
       f.is_regex, f.description, f.active
  FROM log_filters f JOIN intakes i ON i.account_id = f.account_id
   AND (f.all_intakes OR EXISTS (SELECT FROM log_filter_intakes x WHERE x.filter_id = f.id AND x.intake_id = i.id));
DROP TABLE log_filter_intakes;
DROP TABLE log_filters;
