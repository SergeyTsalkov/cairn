# Cairn: notes for working on the code

What Cairn is, and how to deploy, run and upgrade it, is in `README.md`. This
file covers how the code is meant to be changed.

## Checking changes

- `make test` runs everything. Database tests wipe the database they use
  (`cairn_test` via `TEST_DSN`), and refuse one whose name doesn't end in
  `_test`. Run `gofmt -l` and `go vet ./...` too.
- Tests that insert log events need partitions to put them in: call
  `partitions.NewManager(pool).Ensure`, or add a catch-all partition, as the
  webapp tests do.
- Check UI changes in a real browser at desktop and phone widths, with no
  page errors, not just with tests.
- Dev data is in `cairn_dev`:
  - `dev@example.com` / `devpassword` for Example Corp, which has the
    sample data;
  - `hank@globex.com` / `devpassword` for the empty Globex account, for
    checking accounts stay separate.
- Cairn's own connections are pinned to UTC (`internal/db`), but a local
  `psql` session may not be. Write ad-hoc SQL with explicit UTC times
  (`'2026-12-10 00:00+00'`), not `date AT TIME ZONE`.

## Rules that hold everywhere

- **Accounts are isolated tenants.** An account is a company or team, and a
  login is a person in one account, with no permission levels. Every query
  on account data filters by the logged-in account. A new feature needs a
  test that another account can neither see nor change its data (404, not
  403).
- **Accounts, logins and passwords are managed only with `cairnctl`.** The
  web app has no sign-up, password change or reset pages.
- **Times are stored in UTC.** Pages show them in the browser's timezone,
  which a small script reports and the session keeps. Log backup files and
  partition boundaries use UTC.
- **Searches are planned with their real values.** Every connection sets
  `plan_cache_mode = force_custom_plan`. A cached generic plan, chosen for
  one search word, can make another search 100× slower. Give the planner
  concrete values: look up IDs first rather than using subqueries, and ask
  "is there an older event?" as an ordered `LIMIT 1`, not `EXISTS`.
- **Run one `cairn-webapp`, but don't rely on it.** A copy left running by
  mistake, or overlapping during a restart, mustn't double-send alerts or
  double-upload backups. So background work (alerts, deletions, backups)
  claims its work in the database, with advisory locks or claim rows,
  before doing it. Keep that pattern for new jobs.
- **Secrets are write-only in forms.** Webhook headers, bucket keys and the
  like are stored as-is and visible only to their account. A saved secret
  is never echoed back into a form; a blank field keeps it.

## Web app

- **It recreates the look of Papertrail,** the defunct log service:
  - a blue top bar, light grey settings pages with a left menu;
  - a near-black monospace event stream with a fixed bottom bar.
  - Reference screenshots are in `screenshots/`, as WebP; convert them with
    `sips` to view.
  - Severity isn't shown in the stream; it only matters when a search asks
    for it (`severity:err`).
- **Pages are rendered on the server and work without JavaScript.** Scripts
  (`static/*.js`) only add to a page: load-on-scroll, live tail, the
  timezone report.
- **The security policy blocks inline styles and scripts.** Put CSS in
  `static/app.css`, use `<progress>` or SVG attributes rather than `style=`,
  and use `data-` attributes for values scripts need.
- **Link static files with `{{asset "app.css"}}`.** It adds a content hash
  for long caching, and a misspelled name stops the webapp at startup.
- **Bootstrap and Bootstrap Icons come from cdnjs** with SRI hashes, not
  self-hosted.
- **Every protected route takes the login middleware itself** (`in` in
  `webapp.go`). Fiber's route groups would also apply it to routes registered
  after them.
- **A system or group scope is `?system=`/`?group=`,** shown on the viewer's
  picker button. It's separate from the search box.

## cairn-tail

- **It runs on other people's machines,** so it imports none of the server's
  packages: only `internal/tail`, `internal/conffile` and `internal/syslog`.
  Check with `go list -deps ./cmd/cairn-tail`.
- **Over TCP, no line may be lost or sent twice in normal operation.** A file's
  position moves on only once its lines are sent. Files are known by device
  and inode, plus a hash of their first bytes, never by name alone. Changes
  to following or rotation need a test in `tail_test.go`, and
  `TestEndToEnd` must keep passing.
- **Files are checked on a timer,** not with inotify or other per-OS
  notifications. That was weighed and decided: the timer costs about 0.4%
  of a core for 100 files at 1 s. inotify misses changes on network and
  some container mounts, and its queue can overflow, so a timer would still
  be needed as a fallback. It would also need separate code and testing for
  each OS.

## Database

- **pgx with plain SQL,** no ORM, and goose migrations embedded in
  `cairnctl` (`internal/migrations`).
- **Every schema change is a new migration** after `00001_baseline.sql`.
  Don't edit a migration once it may have been applied anywhere.
- **Logs (`syslog_events`) are partitioned by month of `received_at`,** split
  by the intake's `keep_months`. Partitions are dropped a month at a time.
  Daily partitions were benchmarked and rejected: they plan slower, and
  execution was no faster. The offered retention lengths come from
  `[intakes] retention_months`; each length in use adds partitions that
  searches read.
- **Postgres 16 in production** (Ubuntu 24.04); 14 or later works. Search
  uses `pg_trgm` indexes.

## Decided; don't reopen without asking

- Intakes rely on an obscure address and port: no tokens, no rate limits or
  quotas. Non-syslog input is dropped, and intakes can refuse unknown systems.
- Cloudflare fronts the web app directly, with no nginx or Caddy. Cloudflare
  mode refuses non-Cloudflare connections. Its IP list is built into
  `internal/cloudflare`; update it by hand when Cloudflare announces a change.
- Sessions are encrypted cookies with no sessions table. They're revoked by
  bumping `logins.sessions_valid_after`.
- The live tail uses Server-Sent Events.
- Settings backups go to an S3-compatible bucket, and each account's log
  backups to its own bucket. Cairn never deletes from either; lifecycle
  rules on the bucket do.
