# Setup

Target: an Ubuntu/Debian host with systemd (e.g. `shb`). All commands are one-liners.

## 1. Credentials

| Secret | Where to get it |
|---|---|
| `CLAUDE_CODE_OAUTH_TOKEN` | run `claude setup-token` on a machine with a browser (needs a Pro/Max plan). The token is valid for one year. |
| `TELEGRAM_BOT_TOKEN` | Telegram: talk to @BotFather → `/newbot` |
| `X_CONSUMER_KEY`, `X_CONSUMER_SECRET`, `X_ACCESS_TOKEN`, `X_ACCESS_TOKEN_SECRET` | developer.x.com → your app → "Keys and tokens". The app needs Read permission. Generate the access token for your own account. Buy API credits (pay-per-use). |
| `SOCIALDATA_API_KEY` | only for `xsearch`: sign up at [socialdata.tools](https://socialdata.tools), create the key on the dashboard and top up there. |

Telegram chat id: send any message to your new bot, then run:

```sh
curl -s "https://api.telegram.org/bot<TOKEN>/getUpdates" | grep -o '"chat":{"id":[0-9-]*'
```

## 2. Install the Claude Code CLI (on the host)

From Anthropic's signed apt repository (stable channel). No Node.js or npm is needed. Moving a host from the earlier npm install? Do [Moving from npm](#moving-from-npm) instead.

Download the signing key to a temporary file and check it:

```sh
curl -fsSL https://downloads.claude.ai/keys/claude-code.asc -o /tmp/claude-code.asc && gpg --show-keys /tmp/claude-code.asc
```

The only fingerprint printed must be `31DDDE24DDFAB679F42D7BD2BAA929FF1A7ECACE`; if not, stop. Then install the key, add the repository and install:

```sh
sudo install -D -m 0644 /tmp/claude-code.asc /etc/apt/keyrings/claude-code.asc && echo "deb [signed-by=/etc/apt/keyrings/claude-code.asc] https://downloads.claude.ai/claude-code/apt/stable stable main" | sudo tee /etc/apt/sources.list.d/claude-code.list && sudo apt update && sudo apt install claude-code
```

Check the binary the services will find. They run as a dynamic user with the default `PATH`, so a `claude` in your home directory doesn't count. The last line must name the `claude-code` package:

```sh
p=$(env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin sh -c 'command -v claude') && echo "$p" && "$p" --version && dpkg -S "$(readlink -f "$p")"
```

Step 5's first run then tests it inside the services' sandbox.

It never updates itself. To update it (and nothing else):

```sh
sudo apt update && sudo apt install --only-upgrade claude-code
```

### Moving from npm

newsagent can't score or send digests between removing the npm copy and installing the apt one, so pause it first:

```sh
sudo systemctl stop newsagent-poll.timer newsagent-digest.timer newsagent-hourly.timer
```

Remove the npm copy. Depending on how Node.js was installed, npm put its `claude` at `/usr/bin/claude` (where the apt package installs too) or at `/usr/local/bin/claude`. Both `ls` lines must say "No such file or directory", even if `npm` itself failed:

```sh
sudo npm uninstall -g @anthropic-ai/claude-code; ls -l /usr/bin/claude /usr/local/bin/claude
```

`llm.claude_path` must be unset, `claude` or `/usr/bin/claude`; an npm-era path would break every run. This prints the line if it is set:

```sh
grep -n claude_path /etc/newsagent/config.json
```

Then run the key, install and check commands above. Finally, turn newsagent back on and run one poll inside the services' sandbox:

```sh
sudo systemctl start newsagent-poll.timer newsagent-digest.timer newsagent-hourly.timer && sudo systemctl start newsagent-poll.service; sudo journalctl -u newsagent-poll -n 50 --no-pager
```

The log must show no `claude cli` errors (a `scored` line, if there were new items to score). Leave out `newsagent-hourly.timer` from both commands if hourly mode is off.

## 3. Build and copy

```sh
make build && scp newsagent deploy/newsagent-* shb:/tmp/
```

Or build on the host itself (needs Go 1.27.4 or newer, see `go.mod`), in a checkout of this repo:

```sh
git pull --ff-only && make build
```

## 4. Install (on the host)

Install the binary, helper scripts and the systemd units (also to upgrade: run only this command, then the next run of each timer uses the new version):

```sh
sudo install -m 0755 /tmp/newsagent /usr/local/bin/ && sudo install -m 0755 /tmp/newsagent-apply-config /tmp/newsagent-notify-failure /usr/local/sbin/ && sudo install -m 0644 /tmp/newsagent-*.service /tmp/newsagent-*.timer /etc/systemd/system/ && sudo systemctl daemon-reload
```

If you built on the host, run this instead, in the checkout:

```sh
sudo install -m 0755 newsagent /usr/local/bin/ && sudo install -m 0755 deploy/newsagent-apply-config deploy/newsagent-notify-failure /usr/local/sbin/ && sudo install -m 0644 deploy/newsagent-*.service deploy/newsagent-*.timer /etc/systemd/system/ && sudo systemctl daemon-reload
```

**Upgrading with `xsearch.enabled` from a version that used twitterapi.io** (shut down on 2026-12-19): add `SOCIALDATA_API_KEY` to `/etc/newsagent/secrets.env` *before* installing the new binary. Without it the config is invalid and no newsagent command runs, digests included. `config.json` stays as it is, and the saved read position is kept. Once the new version works, delete `TWITTERAPI_IO_KEY`.

The rest of this step is for the first install only: it would overwrite a live `secrets.env` and `config.json`. Create the empty secrets file and open it in your editor:

```sh
sudo install -d -m 0755 /etc/newsagent && sudo install -m 0600 /dev/null /etc/newsagent/secrets.env && sudoedit /etc/newsagent/secrets.env
```

Fill in `secrets.env` using `deploy/secrets.env.example` as a template. The file stays root-only because systemd reads it before dropping privileges.

Copy `deploy/config.example.json` to `/tmp/newsagent-config.json` and edit it: set `telegram.chat_id`, replace or remove the `REPLACE_OR_REMOVE` entry in `x.accounts`, and adjust `llm.interests`. newsagent refuses to start while either placeholder is left. Then validate and install it (prints `config OK` and `installed /etc/newsagent/config.json`):

```sh
sudo /usr/local/sbin/newsagent-apply-config /tmp/newsagent-config.json
```

This runs `newsagent check` in a transient unit with `/etc/newsagent/secrets.env`, so invalid configs never reach the live file; it keeps a timestamped `config.json.bak-<date>` backup and replaces the config atomically.

## 5. First run and enable

```sh
sudo systemctl start newsagent-poll.service; sudo journalctl -u newsagent-poll -n 50 --no-pager
```

```sh
sudo systemctl enable --now newsagent-poll.timer newsagent-digest.timer newsagent-watchdog.timer
```

Optional hourly mode (short updates 09:00–23:00). With `digest.each_item_once` (the default) each item still appears in one message only, so the 08:00 digest holds the overnight news and the 18:00 digest only what came in after the 17:00 update (often little or nothing); set it to `false` to make the dailies recap the hourly updates:

```sh
sudo systemctl enable --now newsagent-hourly.timer
```

Turn it off again with `sudo systemctl disable --now newsagent-hourly.timer`.

With [feedback](#feedback-optional) on, also enable the timer that reads the votes every minute:

```sh
sudo systemctl enable --now newsagent-feedback.timer
```

## Feedback (optional)

With `"telegram": {"feedback": true}` you can vote on what newsagent sends: tap the 👍 or 👎 button under a ping, react to it with 👍 or 👎, or reply to it with `/good` or `/bad`. Taking a reaction back withdraws the vote; a later vote on the same item replaces the earlier one. Votes also count on digest messages that show at most 3 items, for every item in them; only pings and these digest messages get the buttons (alarms and larger digest messages don't). Votes on larger digest messages are ignored (and counted in the log as `votes_on_large_digest_parts`): they are likely about the digest as a whole, and would fill the list with one digest's titles. To vote on single lines of a digest, send their numbers: digest lines are numbered straight through the whole digest (a digest split into several messages, as most daily ones are, goes on in the next message where the last one stopped, e.g. `1.`–`12.`, then `13.`, …), and `/good 3 7` (or `/good 3, 7`) or `/bad 5` (also `/good@yourbot 3`) as a reply to any message of a digest votes for the items of lines 3 and 7, or 5, of that digest, in whichever of its messages they are; a line with several links is one story and votes for all of them. Sent without replying, `/good 3 7` votes on the lines of the latest digest (daily or hourly; pings don't count) sent within the last 24 hours before your message, also when it was split; see the notes below. Each Claude scoring call then gets the titles of the last 20 items you liked and the last 20 you disliked as a hint (the interests still come first).

Votes are read every minute by `newsagent feedback`, run by `newsagent-feedback.timer` (see step 5); polls never read them.

To turn it on for a host that already runs newsagent, and when upgrading a host with feedback on from a version whose polls read the votes (without the timer, such a host no longer reads them): build and copy (step 3), install (the first command of step 4; it also installs the `newsagent-feedback` units and reloads systemd), set `/etc/newsagent/config.json` to `"feedback": true` with `/usr/local/sbin/newsagent-apply-config` (see [Changing the config](#changing-the-config)), then:

```sh
sudo systemctl enable --now newsagent-feedback.timer && sudo systemctl start newsagent-feedback.service; sudo journalctl -u newsagent-feedback -n 20 --no-pager
```

To turn it off, set `"feedback": false` and run `sudo systemctl disable --now newsagent-feedback.timer`.

**Only enable it for a bot token that newsagent alone uses.** newsagent reads the votes with the Bot API's `getUpdates`. A bot's updates can only be read by one program: if another program (e.g. another bot framework) reads updates with the same token, each takes updates away from the other, Telegram answers with a `409 Conflict`, and with a webhook set `getUpdates` doesn't work at all. With `feedback` off (the default), newsagent never calls `getUpdates`.

- Only messages, reactions and button taps from you in your private chat with the bot count (`telegram.chat_id` must be that chat's id, a positive number). Message text is only checked for the two commands and line numbers, never stored or passed on. A number only picks a line from newsagent's own record of that message. A button only says 👍 or 👎 (`callback_data` `v:+1` / `v:-1`); which items it is about comes from newsagent's own record of the message, never from the button.
- Button taps are read within about a minute, like reactions. Then newsagent answers each tap (`answerCallbackQuery`: "Saved 👍", "Saved 👎" or "Not counted") and marks the chosen button with a ✓ (`editMessageReplyMarkup`); a later tap moves the ✓. Telegram shows a progress indicator on the button until it gets the answer, but clients stop waiting after a short time, so the answer can come too late to show (counted in the log as `clicks_answered_too_late`); the ✓ is the confirmation. A vote is stored before it is answered; failed answers or ✓ edits are only logged and never lose a vote. Each answer or edit gets at most 5 s, and they are skipped (logged as `click_calls_skipped`) when less than 20 s of the feedback run's 45 s is left, so a slow Telegram never fails the run. A reaction or reply doesn't move the ✓.
- Numbered replies: only whole numbers, separated by spaces and/or commas (`/good 3 7`, `/good 3,7`, `/good 3, 7`; empty pieces like `3,,7` are skipped), at most 20 different ones (repeats count once). A reply with anything else after the command that contains a digit (`/good 3;7`, `/good 3 and 7`, 21 numbers) is ignored whole (logged as `invalid_line_votes`); words without digits after the command (`/good thanks`) make it a vote on the whole message, as before. Numbers the digest doesn't have are skipped (`line_numbers_out_of_range`; a reply with none left: `line_votes_without_valid_line`), and so are the numbers of a digest message Telegram rejected (the other messages keep their numbers). Messages sent before this feature, and pings, have no line numbers. newsagent confirms a counted numbered vote with a 👌 reaction on it (`setMessageReaction`), under the same 5 s / skip rules as button answers; a failure is only logged.
- Numbered votes without a reply: the digest is the latest one sent before your message's own time (Telegram's date of your message, compared with when newsagent recorded the digest), so an hourly update that goes out after your message doesn't take your vote. The vote is ignored if there is no digest in the 24 hours before your message (`line_votes_without_digest`). The same happens while the latest message before yours was sent by a version before this feature: newsagent can't tell whether it was a ping or a digest, so such votes are ignored until the next digest. `/good` or `/bad` without numbers and without a reply is ignored.
- Digests sent by versions before lines were numbered through the whole digest number each message from 1 and keep working that way: a reply picks lines of the message you reply to, and a vote without a reply on such a digest that went out in several messages is ignored (the numbers are ambiguous; logged as `line_votes_on_split_digests`).
- Replies always reach the bot in a private chat. For reactions, the Bot API docs say the bot "must be an administrator in the chat", which private chats don't have; if your 👍/👎 reactions have no effect (no `feedback read` line in `sudo journalctl -u newsagent-feedback`), reply with `/good` or `/bad` instead.
- Reactions arrive only because newsagent asks for them (`allowed_updates` = `message`, `message_reaction`, `callback_query`); Telegram keeps that setting for the bot.
- Telegram keeps unread updates for 24 hours. Votes made while newsagent doesn't read them for longer are lost.
- Votes on alarms or on messages older than 30 days are ignored. Votes are kept for a year.
- Switching `TELEGRAM_BOT_TOKEN` to another bot: message ids count per bot chat, so the new bot's messages can get ids newsagent recorded for the old one (kept 30 days), and votes on them would count for the old items. Turn feedback off first, or clear the recorded messages (your votes stay) with the units stopped (needs the `sqlite3` CLI): `sudo systemctl stop newsagent-poll.timer newsagent-digest.timer newsagent-hourly.timer newsagent-feedback.timer newsagent-poll.service newsagent-digest.service newsagent-hourly.service newsagent-feedback.service && sudo sqlite3 /var/lib/newsagent/newsagent.db 'DELETE FROM sent_lines; DELETE FROM sent_messages;'`, then switch the token and start the timers you use again (e.g. `sudo systemctl start newsagent-poll.timer newsagent-digest.timer newsagent-feedback.timer`).
- A feedback run fails (and logs `feedback:`) if reading votes fails, e.g. on a `409 Conflict`; votes not yet stored are read again a minute later. A vote is never applied twice with a different result: updates are confirmed to Telegram only after their votes are stored, and reading the same update again gives the same result.

## World news (optional)

Adds geopolitics and economy news from news agencies: at least 70% from BRICS countries, at most 30% from the rest of the world. All changes are in `/etc/newsagent/config.json` on the host. The feeds below were checked in December 2026; Reuters, AP and AFP have no public feeds, Xinhua's feeds stopped in 2018, and Business Standard blocks servers (403).

1. Open a copy of the config:

   ```sh
   cp /etc/newsagent/config.json /tmp/newsagent-config.json && sudoedit /tmp/newsagent-config.json
   ```

2. Paste these lines into the `"feeds": [ … ]` list, after the last feed there. Put a comma after that last feed (`},`), and none after the last line you paste:

   ```json
   {"name": "TASS", "url": "https://tass.com/rss/v2.xml", "region": "brics"},
   {"name": "Sputnik", "url": "https://sputnikglobe.com/export/rss2/archive/index.xml", "region": "brics"},
   {"name": "CGTN", "url": "https://www.cgtn.com/subscribe/rss/section/world.xml", "region": "brics"},
   {"name": "CGTN Business", "url": "https://www.cgtn.com/subscribe/rss/section/business.xml", "region": "brics"},
   {"name": "ET Economy", "url": "https://economictimes.indiatimes.com/news/economy/rssfeeds/1373380680.cms", "region": "brics"},
   {"name": "Agência Brasil", "url": "https://agenciabrasil.ebc.com.br/en/rss/ultimasnoticias/feed.xml", "region": "brics"},
   {"name": "SAnews", "url": "https://www.sanews.gov.za/rss.xml", "region": "brics"},
   {"name": "IRNA", "url": "https://en.irna.ir/rss", "region": "brics"},
   {"name": "Antara", "url": "https://en.antaranews.com/rss/news.xml", "region": "brics"},
   {"name": "The National", "url": "https://www.thenationalnews.com/arc/outboundfeeds/rss/?outputType=xml", "region": "brics"},
   {"name": "Daily News Egypt", "url": "https://www.dailynewsegypt.com/feed/", "region": "brics"},
   {"name": "BBC World", "url": "https://feeds.bbci.co.uk/news/world/rss.xml", "region": "world"},
   {"name": "BBC Business", "url": "https://feeds.bbci.co.uk/news/business/rss.xml", "region": "world"},
   {"name": "Al Jazeera", "url": "https://www.aljazeera.com/xml/rss/all.xml", "region": "world"},
   {"name": "DW", "url": "https://rss.dw.com/xml/rss-en-world", "region": "world"},
   {"name": "France 24", "url": "https://www.france24.com/en/rss", "region": "world"},
   {"name": "FT World", "url": "https://www.ft.com/world?format=rss", "region": "world"},
   {"name": "WSJ World", "url": "https://feeds.content.dowjones.io/public/rss/RSSWorldNews", "region": "world"}
   ```

3. Add geopolitics and the economy to the text of `llm.interests`, e.g. "Cares about: … geopolitics, international relations, macroeconomics, trade, central banks, energy markets." Without this, Claude scores these items low and they never reach the digest.

4. Optional: change the split with `"brics_share"` in the `"digest"` block (default 70: at least 70% BRICS).

5. Save, then install the copy. It validates it with the secrets (prints `config OK`, or the error, e.g. `parse config: …` for a missing comma), backs up the live config and replaces it atomically; an invalid config leaves the live one untouched:

   ```sh
   sudo /usr/local/sbin/newsagent-apply-config /tmp/newsagent-config.json
   ```

6. Run one poll and check its log; it shows `fetched` lines for the new feeds:

   ```sh
   sudo systemctl start newsagent-poll.service; sudo journalctl -u newsagent-poll -n 50 --no-pager
   ```

These feeds add a few hundred items a day, so scoring uses more of your plan; `filter.drop` can cut obvious noise.

## Operations

- Logs: `sudo journalctl -u newsagent-poll -u newsagent-digest -u newsagent-hourly -u newsagent-feedback -u newsagent-backup -u newsagent-watchdog -f`
- Status: `sudo systemd-run --quiet --pipe --wait --collect -p EnvironmentFile=/etc/newsagent/secrets.env /usr/local/bin/newsagent status` (last successful runs including separate daily/hourly digest times, pending backlog, today's X and SocialData reads, source failures, last error)
- What each source and X account brings: the same command with `stats` instead of `status`; see [Alarms](how-it-works.md#alarms)
- Failed units: every `newsagent-*.service` has `OnFailure=newsagent-alert@%n.service`, which runs `newsagent-notify-failure`: a Telegram alert with host, unit, result and time (no log text), repeated at most every 6 hours per unit. It reads the bot token from `secrets.env` and `telegram.chat_id` directly from `config.json`, so it also alerts when a broken config stops the services; requires `curl`.
- Send a digest now: `sudo systemctl start newsagent-digest.service`
- Evaluate scoring/digest changes offline: point `db_path` at a copy of `/var/lib/newsagent/newsagent.db` (or a fixture database) and run `newsagent eval`; it replays the newest 200 scored items with their original age and stored ping/digest context, without reader feedback, and prints feedback agreement, ping/digest overlap, duplicate misses, and call/latency/cost estimates (no messages are sent). Use a fake CLI via `llm.claude_path` to run without a Claude plan (the test suite does this).
- Data: `/var/lib/newsagent/newsagent.db` (SQLite; items are pruned 30 days after they were fetched; items without a publish date after a year, so they are not seen as new again)

### Changing the config

Edit a candidate copy, then apply it:

```sh
cp /etc/newsagent/config.json /tmp/newsagent-config.json && sudoedit /tmp/newsagent-config.json
sudo /usr/local/sbin/newsagent-apply-config /tmp/newsagent-config.json
```

`newsagent-apply-config` runs `newsagent check` with the live secrets in a transient unit, writes a timestamped `config.json.bak-YYYYMMDD-HHMMSS` backup, and atomically replaces `/etc/newsagent/config.json` only if validation passes. An invalid candidate exits nonzero and leaves the live config unchanged. For the first install (no live config yet), it skips the backup.

### Backup and restore

`newsagent backup` writes a timestamped consistent copy of the database to `backup_dir` (default `<directory of db_path>/backups`, resolved to an absolute path even when `db_path` is relative, i.e. `/var/lib/newsagent/backups` by default), mode 0600. The backup uses SQLite's `VACUUM INTO`, so it is safe while other units use the database, and runs a full `PRAGMA integrity_check` first. `backup_dir` must be inside the database directory because the systemd services run as a dynamic user that can only write there; a custom path outside it needs a systemd drop-in giving the service access. `newsagent-backup.timer` runs it daily at 03:30 Istanbul time; enable it with `sudo systemctl enable --now newsagent-backup.timer`. Set `backup_keep` to keep only that many backups: the oldest are deleted after a new one was written. By default all are kept.

Before a schema migration, `newsagent` also saves a snapshot next to the database named `newsagent.db.pre-migrate-<timestamp>-<random>` (mode 0600). Each poll first runs a fast `PRAGMA quick_check`, and a migration a full `PRAGMA integrity_check`; if one fails, the run stops before it changes the database. Schema setup and migration are serialized with a `.migrate.lock` file next to the database, so concurrent opens run them once.

To restore a backup, stop all newsagent units, copy the backup file over the database path, remove stale `-wal` and `-shm` files, then start the timers again:

```sh
sudo systemctl stop newsagent-poll.timer newsagent-digest.timer newsagent-hourly.timer newsagent-feedback.timer newsagent-backup.timer newsagent-watchdog.timer newsagent-poll.service newsagent-digest.service newsagent-hourly.service newsagent-feedback.service newsagent-backup.service newsagent-watchdog.service && sudo cp /var/lib/newsagent/backups/newsagent-backup-YYYYMMDD-HHMMSS.db /var/lib/newsagent/newsagent.db && sudo rm -f /var/lib/newsagent/newsagent.db-wal /var/lib/newsagent/newsagent.db-shm && sudo systemctl start newsagent-poll.timer newsagent-digest.timer newsagent-feedback.timer newsagent-backup.timer newsagent-watchdog.timer
```

Add `newsagent-hourly.timer` if hourly mode is on, and leave out `newsagent-feedback.timer` if feedback is off. Run `sudo sqlite3 /var/lib/newsagent/newsagent.db 'PRAGMA integrity_check;'` first if you want to check the copy; each poll checks it anyway.
- Renew `CLAUDE_CODE_OAUTH_TOKEN` yearly (`claude setup-token`). Until then, polls log `claude cli` errors.
- Dependency updates: Dependabot PRs and the `deps` workflow (govulncheck, Go patch releases; failures in the daily Telegram digest) follow [al-maisan/ci](https://github.com/al-maisan/ci#process). `.go-version` is the Go that CI and the checks use (build releases with the same version: `make build` uses the Go on the machine); bump it in a PR when `go-patch` fails.

## Config reference

| Key | Default | Meaning |
|---|---|---|
| `db_path` | `/var/lib/newsagent/newsagent.db` | SQLite database file |
| `backup_dir` | `<dir of db_path>/backups` (resolved to an absolute path) | directory where `newsagent backup` writes timestamped copies; must be absolute and inside the database directory (the default `/var/lib/newsagent` is the services' `StateDirectory`) |
| `backup_keep` | `0` | how many backups `newsagent backup` keeps (`0`: all). Only files named like its own backups are deleted, and only after a new backup succeeded |
| `timezone` | `UTC` | zone for times shown in digests |
| `max_age` | `48h` | ignore items published earlier than this; must be under 30 days (the retention) |
| `feeds` | `[]` | RSS/Atom feeds: `{"name": …, "url": …}`; names unique and not `hn` or `x`, URLs `http(s)://`. Add `"private": true` for a feed on a LAN/tailnet hostname (only for hosts you control); feeds given by IP address work without it. Only that feed may reach its private host: redirects from other feeds to it are refused. Add `"region": "brics"` or `"region": "world"` to put a feed into the BRICS quota (see `digest.brics_share`); a `world` feed needs at least one `brics` feed |
| `hn.enabled` | `false` | read Hacker News top stories |
| `hn.top_n` | `30` | number of HN top stories to consider (1..500) |
| `x.enabled` | `false` | read X (needs the four `X_*` secrets) |
| `x.max_posts_per_poll` | `25` | 5..100, per request |
| `x.max_posts_per_day` | `200` | hard daily cap (UTC day) on billed reads, including the posts that read posts quote, reply to or repost |
| `x.min_interval` | `1h` | minimum time between X reads |
| `x.mentions` | `false` | read mentions of you; scored as direct messages, pinged only when they score at least `thresholds.urgent`, aren't duplicates and come from someone you follow (an account in `x.accounts` or `xsearch.accounts`, or an author seen in the home timeline or those feeds in the last 30 days); other mentions reach the digest at most |
| `x.accounts` | `[]` | usernames (without `@`) whose posts always go into the digest |
| `x.home_timeline` | `true` | read the home timeline |
| `x.exclude_replies` | `false` | skip replies in the home timeline and the `x.accounts` feeds |
| `xsearch.enabled` | `false` | read X accounts through [SocialData](https://docs.socialdata.tools/reference/get-search-results/) search instead of (or besides) the official API; needs `SOCIALDATA_API_KEY` |
| `xsearch.accounts` | — | usernames (without `@`) to read, 1..100; one search covers many accounts |
| `xsearch.always_digest` | `[]` | subset of `xsearch.accounts` whose posts always go into the digest (like `x.accounts`); the others are scored normally. An account can't be in both `x.accounts` and `xsearch.accounts` |
| `xsearch.exclude_replies` | `false` | skip replies |
| `xsearch.include_reposts` | `true` | include plain reposts (like bell notifications): shown as "@account reposted @author: …", linked to the original post |
| `xsearch.min_interval` | `15m` | minimum time between searches |
| `xsearch.max_posts_per_day` | `2000` | safety cap on posts read per UTC day ($0.20 per 1,000). Searches that find nothing are not counted: 3 per hour are free, the others cost $0.0002 each |
| `llm.claude_path` | `claude` | Claude Code CLI binary |
| `llm.home_dir` | `/var/lib/newsagent` | writable HOME for the CLI |
| `llm.model` | `claude-opus-5-5` | Claude model for scoring, the check before a ping and digests |
| `llm.score_model` | `""` | another model for scoring only (most of the calls), e.g. a cheaper one; empty: `llm.model`. Compare with `newsagent eval` before switching |
| `llm.score_effort` / `llm.digest_effort` | `low` / `medium` | Claude effort levels; the check before each ping uses `score_effort` |
| `llm.interests` | — (required) | what you care about; Claude scores every item against it |
| `llm.examples` | `[]` | up to 20 past items with the score you wanted, e.g. `[{"title": "Linux 7.0 released", "score": 7}]`; shown to Claude in every scoring call to calibrate the scale. Scores are on Claude's own scale, before `thresholds.bias`: don't copy stored scores of a biased source, or the bias counts twice. Titles: 1–200 characters, no control characters; scores 0–10 |
| `llm.score_batch` | `25` | items per scoring call, 5..50; X posts and other sources are scored in separate batches. Up to 200 items are scored per poll |
| `filter.drop` | `[]` | words or phrases (any case, whole words, at most 200, 2..100 characters each) whose items are never sent to Claude; they are stored with score -1 and never ping or reach the digest. Never applies to mentions or to posts that always go into the digest |
| `digest.each_item_once` | `true` | every item appears in one message only; `false`: the 08:00/18:00 digests also repeat what hourly updates showed since the previous daily |
| `digest.brics_share` | `70` | 1..100: minimum percent of BRICS items among the items of `brics` and `world` feeds that digests showed in the last 24 hours (the next digest included); world items over the rest stay pending. Only applies when a feed has `"region": "world"` (see [World news](#world-news-optional)) |
| `digest.near_misses` | `0` | 0..10: how many items that scored 1-2 points below `thresholds.digest` each daily digest shows at its end, picked at random, for you to vote on (`/good 14`). Needs `telegram.feedback`; `0`: off |
| `thresholds.urgent` / `thresholds.digest` | `9` / `6` | minimum score for a ping / a digest line |
| `thresholds.max_urgent_per_poll` | `3` | cap on pings per poll; items vetoed by the check before pinging don't count, but at most twice this many items are checked per poll |
| `thresholds.never_ping` | `[]` | sources whose items reach the digest but never ping: `hn`, `x` (both X sources) or a feed name |
| `thresholds.bias` | `{}` | per-source nudge added to Claude's score, e.g. `{"hn": -1, "LWN": 1}`: keys `hn`, `x` (both X sources, not mentions) or a feed name, values -2..2. The result is clamped to 0–10 and counts for both thresholds, so a +1 source pings from Claude's 8 (with `urgent` 9); the check before each ping still applies, and `never_ping` still wins |
| `thresholds.max_ping_age` | `12h` | items published longer ago never ping (they can still reach the digest); X reposts count from when the original was posted, items without a publish date from when they were fetched; must be > 0. Pings also stop 24 hours after an item was fetched, whatever this is |
| `thresholds.quiet_hours` | off | e.g. `{"from": "23:00", "to": "07:00"}` (in `timezone`, may span midnight): pings in this time arrive without a sound. None is delayed; digests and alarms are not affected |
| `thresholds.rescore_hn_points` / `thresholds.rescore_x_likes` | `200` / `0` | an item that scored below `thresholds.digest` is scored once more when it had fewer than this many HN points / X likes when scored and a later fetch shows at least that many (within 48 hours of its first fetch; `0`: off). A re-scored item can reach the digest but never pings. Engagement numbers only go up. X posts are rarely fetched twice (only new posts are read; a known post mostly comes back through a repost), so X likes mostly stay at their first value and `rescore_x_likes` will rarely fire |
| `telegram.chat_id` | — (required) | chat to send to: a number (negative for groups) or `@channelname` |
| `telegram.feedback` | `false` | add 👍/👎 buttons, read your taps on them, 👍/👎 reactions and `/good`/`/bad` replies on pings (and digest messages with at most 3 items), number digest lines for `/good 3 7` / `/bad 5` votes and use them in scoring (see [Feedback](#feedback-optional)); needs a private `chat_id` (a positive number), a bot token **only newsagent uses** and `newsagent-feedback.timer` |
| `alarms.poll_after` | `1h` | alarm when no poll has succeeded, or Claude calls have kept failing, for this long (`0`: off, then a broken Claude CLI only shows in `newsagent status` and the log); repeated every 6 hours until a poll succeeds; checked by poll, digest and the watchdog timer |
| `alarms.digest_after` | `26h` | alarm when no daily digest has succeeded for this long (`0`: off; hourly updates tracked separately); repeated every 6 hours until a daily digest succeeds; checked by poll, digest and the watchdog timer |
| `alarms.source_failures` | `3` | alarm when a source's fetch fails this many times in a row (`0`: off); cleared when it succeeds. Polls that skip the source (`min_interval`, daily cap) do not count |
| `alarms.quiet_after` | `72h` | warn when a feed or X account that used to bring items regularly has brought nothing new for this long (at least `24h`; `0`: off), or for three times its longest gap of the last 30 days if that is more |
| `alarms.heartbeat_url` | `""` | optional http(s) URL requested after every successful poll or digest, for external host-down monitoring; must resolve to a public address |

The digest schedules live in `newsagent-digest.timer` and `newsagent-hourly.timer` (`OnCalendar=`). `newsagent-watchdog.timer` runs the stale-run checks every 15 minutes, so a stopped poll or digest timer still raises an alarm. The poll timer runs at :07/:22/:37/:52, off the full and half hour, the usual times for scheduled jobs.
