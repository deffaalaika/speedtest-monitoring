# Speedtest Monitoring

A small, always-on internet speed monitor. It runs a speed test on a schedule, charts the last 48 hours on a one-page dark dashboard, and emails you when your connection drops. It is one Go binary that idles at about 15 MB of RAM.

![Dashboard](docs/dashboard.png)

*Default view (last 48 hours). All screenshots use generated demo data.*

![30-day view with the Issues only filter](docs/dashboard-30d.png)

*The same page switched to 30 days, with the history table filtered to issues.*

Providers sell "up to 300 Mbps". This tells you what you actually get, when it dips, and gives you timestamps and numbers to show your ISP when it does.

## Features

- **Scheduled tests** with the official Ookla Speedtest CLI, every 5 to 60 minutes (30 by default).
- **One-page dashboard** (dark, no external requests, works offline) with live download, upload and ping, charts with anomaly markers, stats, a countdown to the next test, and paginated history.
- **Change the time range in the browser.** One click switches between 6 h, 24 h, 48 h, 3 d, 7 d, 14 d and 30 d. Charts, stats and tables all follow, and your choice is remembered. The tests table can be filtered (all, issues only, failed only) and sorted (newest, oldest, slowest download, slowest upload, highest ping).
- **Email alerts** when speed drops abnormally, with a "back to normal" email when it recovers.
- **Few false alarms.** A bad result is retested before anyone is emailed (details below).
- **Tiny footprint.** Pure Go, about 15 MB of RAM, about 0% CPU between tests, and a single 10 MB binary with the UI embedded. SQLite is bundled, so there is no CGO and no external database.
- **Local by design.** It binds to `127.0.0.1` and has no cloud component. Remote access over [Tailscale](#access-it-from-your-phone) takes one command.

## How anomaly detection works

```
test ──► looks bad? ──no──► store, done
              │
             yes
              ▼
   wait 2 min, test again
              │
   still bad? ──no──► log a "blip", no email
              │
             yes
              ▼
   email alert  ──►  keep monitoring  ──►  normal again  ──►  recovery email
```

A result is suspicious when any of these is true:

| Rule | Default |
|------|---------|
| Download or upload is below a hard floor | `MIN_DOWN` / `MIN_UP` = 100 Mbps |
| Download or upload fell more than `DROP_RATIO` below the median of your last 24 healthy tests | 50% |
| Ping is above `PING_MAX` **and** more than 3x your usual ping | 150 ms |
| The test failed or timed out (for example the connection is down) | n/a |

Because the baseline is *your own recent median*, the thresholds follow your line instead of a number you have to tune. Anomalous results are excluded from the baseline, so a long outage does not become the new normal.

Alert emails are rate-limited. There is at least 60 minutes between alerts and a reminder every 6 hours if the problem continues (none while an earlier email is still waiting to leave). A problem that starts inside those 60 minutes is not forgotten: if it is still there once they are over, the next test sends the alert. If the internet itself is down, the email waits in a local outbox and is sent when the connection returns. An email that cannot leave for 7 days is dropped, with an `undelivered` event in the log. If the mail server refuses (a wrong password, for example) or takes an email without confirming it, the next try is an hour later.

All alert, reminder and recovery emails sent on the same day share one subject (`[Speedtest] Internet alerts · Mon 30 Nov`) and are linked with `In-Reply-To` / `References` headers, so Gmail and other clients show them as **one conversation per day** instead of a pile of separate messages. A new day starts a new thread.

An alert email includes what failed and why, current speed against your normal speed against your plan, the server and ISP, and your last 10 results.

## Planned maintenance

When your ISP announces maintenance, register the window so it does not look like an outage:

```bash
cd speedtest-monitoring     # the folder the monitor runs in: .env and data/ are looked up here
./speedtest-monitoring maint add "2026-12-17 01:00" "2026-12-17 05:00" "ISP network maintenance"
./speedtest-monitoring maint list
./speedtest-monitoring maint rm <id>
```

Times are local to the machine. During a window tests keep running (the numbers are useful evidence) but they are flagged `maint`: no retest, no alert or reminder email, and they stay out of the baseline. If an alert was already open when the window began, a healthy test still closes it and sends the recovery email. The dashboard shows a banner before and during the window, shades it on the charts, and `/api/summary` carries a `notice` line. If the maintenance overruns, bad tests in the 30 minutes after the end are still treated as maintenance; a healthy test in that grace period closes the window early, and after it normal alerting resumes.

## Quick start

**Requirements**

- [Ookla Speedtest CLI](https://www.speedtest.net/apps/cli). On macOS, run `brew tap teamookla/speedtest && brew install speedtest`.
- Go 1.26 or newer, to build. There are no other dependencies.

```bash
git clone https://github.com/deffaalaika/speedtest-monitoring.git
cd speedtest-monitoring

cp .env.example .env        # then edit it: your plan speed and email settings
make build                  # or: go build -o speedtest-monitoring .

./speedtest-monitoring test-mail   # optional: check that email works
./speedtest-monitoring             # start it, then open http://localhost:8765
```

The first test runs about 5 seconds after start (or on the usual schedule if a recent test is already stored). The anomaly baseline needs 6 healthy tests, and until then only the hard floors apply.

### Email setup (Gmail)

You do not need your real Google password. Use an App Password, a 16-character key that only works for sending mail and that you can revoke at any time.

1. Turn on 2-Step Verification for your Google account.
2. Open <https://myaccount.google.com/apppasswords>, name it, and click Create.
3. Put it in `.env`:
   ```
   SMTP_USER=you@gmail.com
   SMTP_PASS=abcd efgh ijkl mnop
   ALERT_TO=you@gmail.com
   ```

Any SMTP server works. Set `SMTP_HOST` and `SMTP_PORT` (465 uses implicit TLS and other ports use STARTTLS).

## Run it 24/7

### macOS (launchd)

```bash
make install        # builds, installs a LaunchAgent, starts it
```

It says "Installed" once the dashboard answers. If that does not happen within 15 seconds (the port is taken, for example), it fails and points to the log. The agent starts at login and restarts if it crashes. Logs go to `data/app.log`. To stop it:

```bash
launchctl bootout gui/$(id -u)/local.speedtest-monitoring
```

`make install` also installs a maintenance agent (`local.speedtest-monitoring.maint`). It runs hourly, and once the service process is 7 days old it rotates `data/app.log` to `app.log.1` and restarts the service. A reboot starts a fresh process, so the 7 days count from the reboot. Change the limit with `MAX_DAYS` in the plist's environment.

To open the dashboard from a terminal, add this to `~/.zshrc`:

```bash
source /path/to/speedtest-monitoring/scripts/shell-alias.zsh
```

Then `speed-monitoring` checks that the service is up, starts it if not, and opens the dashboard.

### Linux (systemd)

Save this as `~/.config/systemd/user/speedtest-monitoring.service` and adjust the paths:

```ini
[Unit]
Description=Speedtest Monitoring

[Service]
WorkingDirectory=%h/speedtest-monitoring
ExecStart=%h/speedtest-monitoring/speedtest-monitoring
Restart=always
Nice=10

[Install]
WantedBy=default.target
```

```bash
systemctl --user daemon-reload
systemctl --user enable --now speedtest-monitoring
loginctl enable-linger $USER     # keep running when you are logged out
```

## Access it from your phone

The dashboard has no login, so it stays on localhost. To reach it from your own devices without exposing it to the internet, use [Tailscale](https://tailscale.com). The `serve` command proxies your tailnet to the local port:

```bash
tailscale serve --bg --http=80 localhost:8765
```

Then allow the hostname in `.env` (the app rejects unknown `Host` headers, which blocks DNS-rebinding attacks) and restart:

```
ALLOWED_HOSTS=my-machine,my-machine.your-tailnet.ts.net
DASHBOARD_URL=http://my-machine/
```

`DASHBOARD_URL` is the link in the alert emails. Without it they point at `localhost`, which only opens on the machine that runs the monitor.

Open `http://my-machine` on any device signed in to your tailnet. Traffic is encrypted by WireGuard. Do not set `BIND=0.0.0.0` on an untrusted network.

## Configuration

Everything is an environment variable or a line in `.env`. Real environment variables win over `.env`. In `.env`, a `#` after a space starts a comment; put a value that contains one in quotes. A setting that should be a number but is not keeps its default, and the log says so.

| Variable | Default | Meaning |
|----------|---------|---------|
| `SMTP_USER`, `SMTP_PASS` | none | SMTP login (Gmail App Password) |
| `ALERT_TO` | `SMTP_USER` | Where alerts go |
| `SMTP_HOST`, `SMTP_PORT` | `smtp.gmail.com`, `465` | SMTP server |
| `PLAN_MBPS` | `300` | Your advertised speed, used for the plan line and percentages |
| `INTERVAL_MIN` | `30` | Minutes between tests, clamped to 5 to 60 |
| `STORE_DAYS` | `30` | How long history is kept |
| `DISPLAY_H` | `48` | Default time range when the dashboard is opened for the first time. Afterwards the buttons in the page decide |
| `PORT`, `BIND` | `8765`, `127.0.0.1` | Dashboard address |
| `ALLOWED_HOSTS` | none | Extra allowed `Host` headers (comma separated) |
| `DASHBOARD_URL` | `http://localhost:PORT` | Link to the dashboard in emails: a full `http` or `https` address without a user name |
| `MIN_DOWN`, `MIN_UP` | `100` | Hard floors in Mbps |
| `DROP_RATIO` | `0.5` | Fraction below the median that counts as a drop |
| `PING_MAX` | `150` | Ping ceiling in ms |
| `RETEST_DELAY` | `120` | Seconds before the confirmation test |
| `COOLDOWN_MIN` | `60` | Minimum minutes between alert emails |
| `REMINDER_H` | `6` | Reminder interval while a problem lasts |
| `SPEEDTEST_BIN` | auto | Path to the Ookla CLI |
| `DATA_DIR` | `data` | Where the SQLite database lives |
| `ENV_FILE` | `.env` | Alternate config file |

## Heads up: bandwidth

A full speed test saturates your line for about 30 seconds. On a 300 Mbps connection that is **roughly 0.5 to 1 GB per test**, so about 25 to 50 GB a day at the default interval. That is fine on most home fibre plans. If your plan is metered or has a fair-use cap, raise `INTERVAL_MIN` (the maximum is 60).

## Heads up: rate limits

Ookla limits how often one IP may run its CLI. Community reports suggest roughly two tests per rolling hour, and a block lasts about 1.5 h (retrying extends it). Cloudflare's speed endpoints also answer `429 Too Many Requests` after a burst of tests (observed after about 7 full tests in 15 minutes, block of about 1 h). Keep `INTERVAL_MIN` at 30 or more and do not run speed tests by hand while the monitor is on.

How the monitor copes:
- Scheduled tests use Ookla. Confirmation retests use a built-in Cloudflare test (`speedtest-monitoring once-cf`), so they never spend Ookla's budget. These rows show `Cloudflare CGK` as server and are left out of the baseline.
- If Ookla refuses a scheduled test, that round uses Cloudflare and Ookla rests for at least 90 minutes (2 h max).
- If both refuse, the round is skipped with a `throttled` event. A refusal is never reported as an outage.
- If Cloudflare refuses a confirmation retest (429, or any other error page), the result stays unconfirmed: an `unconfirmed` event, no email, and the next test runs at its usual time.

## Commands

```
speedtest-monitoring              run the monitor and dashboard
speedtest-monitoring once         run one test, print the JSON result, store nothing
speedtest-monitoring once-cf      the same with the built-in Cloudflare test
speedtest-monitoring maint        add, list and remove planned maintenance windows
speedtest-monitoring test-mail    send a sample alert + recovery pair to verify SMTP and threading
speedtest-monitoring version
```

## HTTP API

The dashboard is a thin client over a small JSON API.

| Endpoint | Returns |
|----------|---------|
| `GET /api/data?hours=48` | Rows for the chosen range, baseline, stats, schedule state, plus the latest test and latest successful one whatever the range (`last`, `last_ok`, `stale`). `hours` is clamped to 1 h .. `STORE_DAYS`, default `DISPLAY_H` |
| `GET /api/tests?limit=15&offset=0` | History (limit is at most 100). Optional: `hours=` range, `status=issues\|failed`, `sort=newest\|oldest\|down\|up\|ping` |
| `GET /api/events?limit=10&offset=0` | Alert and anomaly log. Optional: `hours=`, `sort=newest\|oldest` |
| `GET /api/summary` | A compact status card for a dashboard hub: `status` (`idle`, `ok`, `warn`, `alert`), the latest good download, upload and ping, and the last 24 hours of download speeds as `series` (`null` for failed tests) |

JSON responses are gzip-compressed when the client supports it, which keeps a 30-day view small over mobile data.

The page loads the API with relative paths, so it also works behind a reverse proxy that mounts it under a sub-path such as `/speed/`.

## Data

Everything is in `data/speedtest.db` (SQLite, WAL mode). Back it up by copying the file while the monitor is stopped or with `sqlite3 data/speedtest.db ".backup backup.db"`. Rows older than `STORE_DAYS` are pruned automatically. Even at 30-minute intervals, a year of results is only a few MB.

## Development

```bash
make test        # go vet + unit tests; the page script tests also run if Node.js is installed
make run
```

```
main.go        CLI entry point and signal handling
config.go      env / .env loading
app.go         scheduler, retest logic, alert state machine
anomaly.go     the detection rules (pure function, unit tested)
speedtest.go   runs the Ookla CLI and parses its JSON
cftest.go      built-in Cloudflare speed test (retests, and when Ookla refuses)
maint.go       planned maintenance windows and their command line
mail.go        email rendering and SMTP delivery, with an outbox for retries
db.go          SQLite storage and the baseline calculation
server.go      HTTP server and JSON API
web/index.html the whole dashboard (embedded into the binary)
```

## Troubleshooting

- **No tests appear.** Run `./speedtest-monitoring once`. If it reports that it cannot find the CLI, install Ookla's `speedtest` or set `SPEEDTEST_BIN`. Services started by launchd or systemd have a minimal `PATH`.
- **No emails.** Run `./speedtest-monitoring test-mail` and read the error. Gmail needs 2-Step Verification and an App Password, not your normal password.
- **`403 forbidden` through Tailscale.** Add the hostname you are using to `ALLOWED_HOSTS`.

## Security notes

- There is no authentication. Keep it on localhost or behind a private network such as Tailscale.
- Secrets live only in `.env`, which is gitignored. Run `chmod 600 .env`.
- The Ookla CLI is invoked with `--accept-license --accept-gdpr`, so by running this you accept [Ookla's terms](https://www.speedtest.net/about/eula).

## License

[MIT](LICENSE)
