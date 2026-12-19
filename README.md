# Cairn

Cairn collects syslog from your servers and devices and gives you a web app to
watch, search and alert on it. Point a system's syslog at Cairn and its logs
appear in a live, scrolling event viewer within a second. From there you can
search them (`sshd "Failed password" -host:bastion`), save searches, group
systems, and have searches checked every few minutes, posting new matches to
Slack or any webhook.

It's built for a modest fleet, around 50 systems and a few GB of logs a month,
run by one organisation. Within one installation, accounts are fully separate
tenants (one per company or team), each with its own logins, systems, intakes,
searches and alerts.

- **Receiving:** syslog over UDP and TCP, RFC 3164 and 5424, both TCP framings.
  Each *intake* is a port owned by one account. Systems appear automatically
  as they send, or only known systems are accepted. Log filters, for
  all intakes or chosen ones, drop noise before it's stored.
- **Viewing:** a live tail that also scrolls back through history, a
  dashboard of groups and saved searches, and a search language with fields,
  phrases, wildcards and `OR`.
- **Watch page:** each login picks saved searches, across groups, whose new
  matches it wants in one stream, meant to be left open in a tab. New lines are
  counted in its title, and its tab icon turns red, until marked seen. Lines
  that have been dealt with can be dismissed.
- **Alerts:** a saved search checked every 1 minute to 1 day, firing on "at
  least N new matches" or "no new matches", sent to a webhook whose body and
  headers you can shape.
- **Keeping things:** each intake chooses how many months to keep logs. Cairn
  takes settings backups to an S3-compatible bucket, and each account can have
  its logs uploaded daily to its own bucket.

## How it fits together

| Program | What it does | Runs |
|---|---|---|
| `cairn-receiver` | Listens on every intake's port, parses and stores logs in batches, and keeps the monthly log partitions (creating new ones, dropping expired ones). Picks up new or changed intakes within seconds. | Always, one copy |
| `cairn-webapp` | The web app. Also runs alerts, deletions requested in the app, settings backups and accounts' log backups. | Always |
| `cairnctl` | Admin tool: database migrations, accounts and logins, backups and restores. | When needed |
| `cairn-tail` | Follows log files on other machines and sends their new lines to an intake. Has its own config file. | On each machine whose files you want |
| `cairn-loggen` | Sends a stream of fake syslog, for testing. | When needed |

The first three read the same TOML config file, `./config.toml` by default,
and share one PostgreSQL database. To use another file, run
`cairn-receiver path`, `cairn-webapp path` or `cairnctl -config path <command>`.
The receiver and webapp restart independently, so restarting the webapp never
interrupts logging.

Accounts and logins are created only with `cairnctl`; there's no sign-up page
and no password reset by email. Everything else (intakes, groups, searches,
alerts, backups) is managed in the web app by the account's own logins.

## Requirements

- **Linux** (any recent distribution; Ubuntu 24.04 is assumed below).
- **PostgreSQL 14 or later**; 16 is what Ubuntu 24.04 ships. Cairn uses the
  `pg_trgm` extension, which comes with Postgres and which the database owner
  can enable without being a superuser.
- **Go 1.26** to build. The programs are single static binaries, so you can
  build elsewhere and copy them over.
- **Disk:** plan for about 3–4× your raw log volume. Logs are stored parsed,
  with search indexes. Settings → Usage and `cairnctl partitions list` show
  the real numbers once it's running.

## Building

```sh
make build                                    # into ./bin
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 make build   # from a Mac, for a Linux server
make test                                     # see Development below
```

## First deployment

The paths here are suggestions: binaries in `/opt/cairn/bin`, config in
`/etc/cairn`, and a `cairn` system user to run as.

1. **Create a user and copy the binaries:**

   ```sh
   sudo useradd --system --home /var/lib/cairn --create-home --shell /usr/sbin/nologin cairn
   sudo mkdir -p /opt/cairn/bin /etc/cairn
   sudo cp bin/cairn-receiver bin/cairn-webapp bin/cairnctl /opt/cairn/bin/
   ```

2. **Create the database:**

   ```sh
   sudo apt install postgresql
   sudo -u postgres createuser --pwprompt cairn
   sudo -u postgres createdb -O cairn cairn
   ```

3. **Write the config.** Copy `config.example.toml` to
   `/etc/cairn/config.toml` and edit it; every setting is explained there.
   At least:
   - `[database]`: the password from step 2.
   - `[webapp] session_key`: generate one with `cairnctl gen-key`.
   - `[webapp] listen`, and for HTTPS `tls_cert`/`tls_key` (see
     [Cloudflare](#cloudflare)).
   - `[webapp] receiver_host`: the name systems send syslog to, and
     `public_url`: the address people use for the web app.

   The file holds secrets, so keep it private to the cairn user:

   ```sh
   sudo chown root:cairn /etc/cairn/config.toml && sudo chmod 640 /etc/cairn/config.toml
   ```

4. **Create the tables:**

   ```sh
   alias cairnctl='sudo -u cairn /opt/cairn/bin/cairnctl -config /etc/cairn/config.toml'
   cairnctl migrate up
   ```

5. **Create an account and a login:**

   ```sh
   cairnctl account add "Example Corp"
   cairnctl login add joe@example.com --account "Example Corp"   # prompts for a password
   ```

6. **Open the firewall** for syslog: the `intake_ports` range (default
   15514–15999), UDP and TCP, from the systems that will send. Also open the
   web app's port, or just 443 if it sits behind Cloudflare.

7. **Start `cairn-receiver` and `cairn-webapp`** (next section), log in, and
   create an intake under Settings → Intakes. The dashboard's **Add Systems**
   page then shows the rsyslog, syslog-ng and `logger` lines for sending to
   it.

## Running

`cairn-receiver` and `cairn-webapp` are long-running programs. Use whatever
keeps a program running on your servers: systemd, supervisord, runit, a
container, or even a `tmux` session. Each needs:

- **The command:**
  `/opt/cairn/bin/cairn-receiver /etc/cairn/config.toml`, and the same
  for `cairn-webapp`.
- **To run as the `cairn` user,** not root.
- **To restart if it exits.** Both exit on startup errors (a bad config,
  pending migrations, an unreachable database) with the reason in their
  output, so look there if one won't stay up.
- **SIGTERM (or Ctrl-C) to stop.** The receiver stores what it has buffered
  before exiting, and the webapp finishes requests in flight.

Both log to standard output.

For example, with tmux:

```sh
sudo -u cairn env SHELL=/bin/sh tmux new-session -d -s cairn-receiver '/opt/cairn/bin/cairn-receiver /etc/cairn/config.toml'
sudo -u cairn env SHELL=/bin/sh tmux new-session -d -s cairn-webapp   '/opt/cairn/bin/cairn-webapp /etc/cairn/config.toml'
sudo -u cairn tmux attach -t cairn-webapp      # to watch its output; Ctrl-B D to leave it running
```

`SHELL=/bin/sh` matters: tmux runs commands with the user's shell, and the
`cairn` user's is `nologin`, so without it nothing starts. tmux doesn't
restart a program that exits, so it's best for trying things out.

Other things to know:

- **Ports below 1024,** such as 443 for the web app or 514 for syslog, need
  the capability to bind them. Grant it to the binaries with
  `sudo setcap cap_net_bind_service=+ep /opt/cairn/bin/cairn-webapp`, and
  again after each upgrade, since copying a new binary drops it.
- **Run one of each.** The receiver owns the intake ports. If a second
  `cairn-webapp` is ever left running by mistake, its background jobs
  (alerts, deletions, backups) won't double up, because they claim their
  work in the database.

## Cloudflare

Cairn is designed to sit behind Cloudflare's proxy, without nginx or Caddy in
front. Syslog can't go through Cloudflare, so it uses a separate,
unproxied name.

1. **DNS:**
   - **For the web app,** e.g. `logs.example.com`: a proxied record (orange
     cloud).
   - **For syslog,** e.g. `syslog.example.com`: a DNS-only record (grey
     cloud) to the same server.
   - Set `receiver_host = "syslog.example.com"` and
     `public_url = "https://logs.example.com"`.
2. **HTTPS:** set SSL/TLS mode to **Full (strict)**. Create an Origin
   Certificate (SSL/TLS → Origin Server), save the certificate and key as PEM
   files readable by the cairn user, and set `tls_cert`, `tls_key` and
   `listen = "0.0.0.0:443"`.
3. **Cloudflare mode:** set `behind_cloudflare = true`. The webapp then:
   - refuses any connection that doesn't come from Cloudflare's IP ranges
     (plus `allowed_ips`), so the server can't be reached around Cloudflare;
   - takes each visitor's address from `CF-Connecting-IP` for logging and
     the login rate limit;
   - marks cookies `Secure`.
4. **Syslog ports:** these are open to the internet on the grey-cloud name.
   Restrict them in the firewall to your systems' addresses where you can.
   Cairn drops anything that isn't syslog, and on intakes set to accept only
   known systems, logs from unknown systems.

The live viewer keeps a connection open for new events and sends a keep-alive
every 15 seconds, well inside Cloudflare's 100-second idle limit, so it
works through Cloudflare with no extra settings.

## Sending logs

The dashboard's **Add Systems** page has ready-to-paste lines for rsyslog and
syslog-ng for each intake, and a `logger` command for testing. For rsyslog over UDP, that's a
file like `/etc/rsyslog.d/90-cairn.conf` containing:

```
*.* @syslog.example.com:15514
```

Use `@@` for TCP. Systems are named by the hostname in their messages, and
show up on the dashboard as they first send.

### Log files: cairn-tail

For programs that write their own log files rather than to syslog, run
`cairn-tail` on the same machine. It follows the files and sends each new
line to an intake, named after the file it came from.

1. Build it for the machine, for example `GOOS=linux GOARCH=amd64 go build
   -o bin/linux/ ./cmd/cairn-tail`, and copy `bin/linux/cairn-tail` there.
   It's a single file with nothing else to install.
2. Copy `cairn-tail.example.toml` next to it as `cairn-tail.toml`, and set
   the intake's address and port, and the files or folders to follow. The
   example explains every setting.
3. Run `cairn-tail /path/to/cairn-tail.toml`, as the user that owns the
   log files, and keep it running as you would the receiver (see Running).
   It only logs problems.

What to expect:

- **Rotation is handled,** both by renaming and by copying and truncating.
  After a rename, the old file's last lines are still sent, before the new
  file's.
- **Restarts resume where they left off.** Lines written while it was
  stopped are sent when it starts again. Positions are kept in
  `cairn-tail.state`, next to the config file.
- **New config entries start at the end** of the files they find, so
  adding one doesn't send years of old logs. Files that appear later are
  sent from the start.
- **UDP by default, TCP if you choose.** Set `protocol` to match the
  intake. Over UDP, lines can be lost without notice if the intake is down
  or the network drops them, and long lines are cut to 8 KiB. Over TCP, if
  the intake can't be reached, lines wait in their files and are sent once
  it's back: after a broken connection a few may arrive twice, but none are
  lost.
- **Times are when a line was read,** within a second of it being written,
  except after an outage, when a backlog arrives with the time it was sent.
- **Each line is one event.** A multi-line stack trace arrives as one event
  per line. Over TCP, lines over 63 KiB are cut to that.
- **Linux and macOS.** It checks files once a second rather than relying on
  filesystem notifications.

## Backups

**Settings backups** cover accounts, logins, systems, groups, intakes, saved
searches, alerts and log backup settings, but not logs.

- **Turning them on:** set the `[backup]` section to an S3-compatible bucket,
  such as Cloudflare R2 or AWS S3.
- **When they run:** `cairn-webapp` uploads one every `interval_minutes` (default
  hourly), named
  `cairn/settings/cairn-settings-2026-12-11T15-04-05Z.json.gz`.
- **Cairn never deletes old backups.** Add a lifecycle rule to the bucket
  that deletes objects under the prefix after, say, 90 days.
- **They contain password hashes and webhook and bucket credentials.** Keep
  the bucket private.
- **Checking on them:**
  - `cairnctl backup status` shows the last success or failure.
  - `cairnctl backup list` lists what's in the bucket.
  - `cairnctl backup now` takes one immediately.

**Restoring** onto a new server:

```sh
sudo -u postgres createdb -O cairn cairn
cairnctl migrate up-to <version>   # the backup's schema version; restore tells you if it differs
cairnctl restore latest            # or a name from "backup list", or a local .json.gz file
cairnctl migrate up                # if you migrated to an older version above
```

Restore only loads into an empty database, all or nothing. Then start the
receiver and webapp, and logs flow again.

**Log backups** are per account, under Settings → Log Backups in the web app.
- **What's uploaded:** each UTC day's logs, as a gzipped text file in the
  viewer's format, to the account's own bucket, two hours after the day ends.
- **Uploaded days are never changed or deleted** by Cairn.
- **The page lists recent uploads** and shows any failures.

Logs themselves aren't in the settings backups. Their copies are the log
backups, or Postgres-level backups if you also want those (`pg_dump`, or
continuous archiving with a tool like pgBackRest).

## Upgrading

1. **Build** the new binaries.
2. **Take a settings backup**, if they're configured: `cairnctl backup now`.
3. **Stop** `cairn-webapp` and `cairn-receiver`.
4. **Copy in the new binaries** (and redo `setcap` if you use it).
5. **Migrate the database:** `cairnctl migrate up`. Use the new `cairnctl`;
   `cairnctl migrate status` shows what's applied.
6. **Start** `cairn-receiver`, then `cairn-webapp`.

Both programs refuse to start while migrations are pending, so you can't
start them half-upgraded by mistake.

While the receiver is stopped, UDP syslog sent to it is lost. Keep the gap
short, or have senders use TCP with a disk queue (rsyslog's `queue.type`) if
gaps matter.

To go back, run `cairnctl migrate down` once per migration the new version
added (`cairnctl migrate status` lists them), then start the old binaries.

## Administration

`cairnctl` with no arguments lists every command. The common ones:

```sh
cairnctl account list | add <name> | del <name> [--purge]
cairnctl login list [--account <name>]
cairnctl login add <email> --account <name>
cairnctl login passwd <email>          # sets a new password and logs out that login
cairnctl login del <email>
cairnctl intake list                   # intakes are usually managed in the web app
cairnctl partitions list               # log storage by month, sizes and drop dates
cairnctl backup status | list | now
```

Retention is per intake: logs are dropped a month at a time, once the whole
month is older than the intake's "keep N months". The receiver does this
hourly, and `cairnctl partitions list` shows when each month goes. The
lengths offered are set by `[intakes] retention_months`.

## Development

You need Go and a local PostgreSQL.

```sh
createdb cairn_dev
createdb cairn_test                      # the tests wipe it; its name must end in _test
cp config.example.toml config.toml       # set [database] db = "cairn_dev", and a session_key
make build
bin/cairnctl migrate up
bin/cairnctl account add "Example Corp"
bin/cairnctl login add dev@example.com --account "Example Corp"
bin/cairn-receiver &
bin/cairn-webapp                         # http://localhost:8080
```

To send test traffic, create an intake in the web app, then run
`bin/cairn-loggen -target 127.0.0.1:15514 -rate 20`. Add `-proto tcp`, or
`-junk 0.1` to mix in noise; `-h` lists the rest.

`make test` runs everything. Database tests use `postgres:///cairn_test` over
the local socket; set `TEST_DSN` to use another. They refuse to run against
a database whose name doesn't end in `_test`.

Code layout:
- **`cmd/`:** one directory per program.
- **`internal/`:** the shared packages. `receiver` and `syslog` handle
  intake; `events` and `query` handle search; `webapp` has its templates and
  static files; `migrations` holds the schema.
