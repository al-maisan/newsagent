# Operations

Running newsagent on a host set up as in [Setup](setup.md).

- [Commands](#commands)
- [Everyday tasks](#everyday-tasks)
- [What a source brings](#what-a-source-brings)
- [Schedule](#schedule)
- [Backup and restore](#backup-and-restore)
- [Troubleshooting](#troubleshooting)
- [For maintainers](#for-maintainers)

## Commands

```
newsagent [-config path] [-days n] poll|digest|hourly|feedback|backup|eval|watchdog|status|stats|check
```

| Command | What it does | Run by |
|---|---|---|
| `poll` | fetch all sources, store new items, score them with Claude, send pings | `newsagent-poll.timer`, every 15 minutes |
| `digest` | group the notable items into a digest and send it | `newsagent-digest.timer`, 08:00 and 18:00 |
| `hourly` | short update with notable items no digest or update showed yet; sends nothing if there are none | `newsagent-hourly.timer` (optional), 09:00–23:00 except 18:00 |
| `feedback` | read your votes from Telegram; exits at once unless `telegram.feedback` is on | `newsagent-feedback.timer` (optional), every minute |
| `backup` | write a copy of the database to `backup_dir` | `newsagent-backup.timer` (optional), daily at 03:30 |
| `watchdog` | alarm if polls or digests have stopped, e.g. because a timer is off | `newsagent-watchdog.timer`, every 15 minutes |
| `status` | print the last successful runs, the backlog, today's X and SocialData reads, failing sources and the last error | you |
| `stats` | print what each source and X account brought, and each day's runs and Claude usage (see [What a source brings](#what-a-source-brings)) | you |
| `eval` | score stored items again to compare models or settings; sends nothing (see [Eval](how-it-works.md#eval)) | you |
| `check` | check the config and the secrets, print `config OK` or the errors (no database, no network) | you |

- `-config`: the config file. Default: `/etc/newsagent/config.json`.
- `-days`: how many days `stats` shows, 1 to 30. Default: 30, as long as items are kept.
- Flags go before the command.
- Each run does one command and exits; the timers do the scheduling.
- Exit code `0` on success, `1` on any error. A poll that only could not score because Claude is busy or at its usage limit counts as a success. Logs go to stderr (the journal under systemd).

## Everyday tasks

Show the status:

```sh
sudo systemd-run --quiet --pipe --wait --collect -p EnvironmentFile=/etc/newsagent/secrets.env /usr/local/bin/newsagent status
```

Follow the logs:

```sh
sudo journalctl -u newsagent-poll -u newsagent-digest -u newsagent-hourly -u newsagent-feedback -u newsagent-backup -u newsagent-watchdog -f
```

Send a digest now:

```sh
sudo systemctl start newsagent-digest.service
```

Once a year, renew the Claude token: run `claude setup-token` on a machine with a browser and put the new `CLAUDE_CODE_OAUTH_TOKEN` into `/etc/newsagent/secrets.env`. With an expired token, polls log `claude cli` errors and you get an [alarm](how-it-works.md#alarms).

## What a source brings

`newsagent stats` helps you decide which feeds and accounts to keep. This shows the last 7 days (without `-days 7`: the last 30):

```sh
sudo systemd-run --quiet --pipe --wait --collect -p EnvironmentFile=/etc/newsagent/secrets.env /usr/local/bin/newsagent -days 7 stats
```

It prints one line per source, for the items fetched in that time:
- how many items it brought, and the percent of the scored ones in each score range; the ranges follow `thresholds.digest` and `thresholds.urgent` (by default 0-3, 4-5, 6-8, 9-10);
- items without a model score: filtered (`filter.drop`), merged with the same story from another source, given up (scoring failed too often or the item got too old), still waiting;
- items shown in digests, pings, your votes, and when the newest item was published.

Below that, each account of `x.accounts` and `xsearch.accounts` with its posts and the time of the newest, accounts without any post first. A repost counts only for the first account that shared it, so accounts that mostly repost can look silent. It sends nothing and changes no items.

Between the two, one line per day sums up its polls and digests:
- how many ran, how many found Claude busy or failed, and how long the longest took;
- new and scored items, the most items waiting for a score, and the most world items held back by the BRICS quota;
- Claude's calls, tokens and cost estimate. The estimate is the CLI's price at API rates, not what your plan costs. Calls that ended without a result are not in it.

These records hold numbers only and are deleted after 90 days.

## Schedule

The times are in the timer files (`OnCalendar=`). Digest, hourly update and backup times are in the zone `Europe/Istanbul`. `timezone` in the config does not change them. To change the digest times, make an override. The empty `OnCalendar=` line removes the old times; put your own times and zone into the second one:

```sh
sudo systemctl edit newsagent-digest.timer
```

```ini
[Timer]
OnCalendar=
OnCalendar=*-*-* 07,19:00:00 Europe/Berlin
```

Unlike an edit of the timer file itself, an override survives an upgrade. If digests come less than once a day, raise `alarms.digest_after` too.

Polls run at :07, :22, :37 and :52 (plus up to a minute), off the full and half hour, the usual times for scheduled jobs.

## Backup and restore

The database is `/var/lib/newsagent/newsagent.db` (SQLite). Items are deleted 30 days after they were fetched; items without a publish date after a year, so they are not seen as new again.

Turn on the daily backup:

```sh
sudo systemctl enable --now newsagent-backup.timer
```

- Backups go to `/var/lib/newsagent/backups/newsagent-backup-YYYYMMDD-HHMMSS.db` (UTC time, mode 0600). It is safe to make one while newsagent runs.
- All backups are kept unless you set `backup_keep`.
- They are on the same disk as the database. Copy them to another machine if you want to survive a disk failure.
- `backup_dir` must be inside the database's directory, since the services can only write there. Another place needs a different `db_path` and a systemd drop-in that gives the services access.

To restore a backup, put its name into this command. It stops all units, copies the backup over the database, removes the old `-wal` and `-shm` files and starts the timers again:

```sh
sudo systemctl stop newsagent-poll.timer newsagent-digest.timer newsagent-hourly.timer newsagent-feedback.timer newsagent-backup.timer newsagent-watchdog.timer newsagent-poll.service newsagent-digest.service newsagent-hourly.service newsagent-feedback.service newsagent-backup.service newsagent-watchdog.service && sudo cp /var/lib/newsagent/backups/newsagent-backup-YYYYMMDD-HHMMSS.db /var/lib/newsagent/newsagent.db && sudo rm -f /var/lib/newsagent/newsagent.db-wal /var/lib/newsagent/newsagent.db-shm && sudo systemctl start newsagent-poll.timer newsagent-digest.timer newsagent-feedback.timer newsagent-backup.timer newsagent-watchdog.timer
```

Change the list of timers at the end to those you use: add `newsagent-hourly.timer` if hourly updates are on, leave out `newsagent-feedback.timer` if feedback is off. Each poll checks the database first. To check it yourself (needs the `sqlite3` CLI):

```sh
sudo sqlite3 /var/lib/newsagent/newsagent.db 'PRAGMA integrity_check;'
```

newsagent also saves a copy (`newsagent.db.pre-migrate-<timestamp>-<random>`) next to the database before an upgrade changes its structure. See [Reliability](how-it-works.md#reliability).

## Troubleshooting

Look at the [status](#everyday-tasks) and the logs first. To check the live config, use this command; a plain `newsagent check` doesn't have the secrets and always reports both tokens as missing:

```sh
sudo systemd-run --quiet --pipe --wait --collect -p EnvironmentFile=/etc/newsagent/secrets.env /usr/local/bin/newsagent check
```

| Message | What to do |
|---|---|
| `read config: open /etc/newsagent/config.json: no such file or directory` | create the config, or pass `-config path` |
| `status=243/CREDENTIALS` in the unit's log | `/etc/newsagent/config.json` is missing |
| `read config: open /etc/newsagent/config.json: permission denied` | the file is root-only: run the command with `sudo`. In a unit's log: the unit is older than the file's mode, see [Upgrade](setup.md#upgrade) |
| `parse config: json: unknown field "…"` | a key is misspelled or in the wrong block; compare with the [config reference](configuration.md#config-reference) |
| `CLAUDE_CODE_OAUTH_TOKEN is missing (run: claude setup-token)` or `TELEGRAM_BOT_TOKEN is missing` | the secret is not in the environment: use the command above, or add it to `/etc/newsagent/secrets.env` |
| `x is enabled but X_CONSUMER_KEY, … is missing` | add the four X secrets, or set `x.enabled` to `false` |
| `x.accounts: "REPLACE_OR_REMOVE" is not a valid username (no @)` or `telegram.chat_id "REPLACE_WITH_CHAT_ID" must be a number or @channelname` | a placeholder of the example config is still there |
| `claude cli: …` in the log | the Claude Code CLI is missing, its token ran out, or the plan's usage limit is hit; see [setup step 2](setup.md#2-install-the-claude-code-cli-on-the-host) |
| `feedback: … 409 …` | another program reads the same bot's updates; see [Feedback](feedback.md#use-a-bot-of-its-own) |

A 🔴 message in Telegram means that a systemd unit failed. It names the host, the unit, the result and the time, but shows no log text; look at the unit's log. It needs `curl` on the host. All alarms: [Alarms](how-it-works.md#alarms).

## For maintainers

Dependency updates (Dependabot PRs and the `deps` workflow: govulncheck, Go patch releases) follow [al-maisan/ci](https://github.com/al-maisan/ci#process); failures are in its daily Telegram digest. `.go-version` is the Go that CI and the checks use. Bump it in a PR when `go-patch` fails, and build releases with that version: `make build` uses the Go on your machine.
