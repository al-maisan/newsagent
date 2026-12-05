# Setup

Target: an Ubuntu/Debian host with systemd (e.g. `shb`). All commands are one-liners.

## 1. Credentials

| Secret | Where to get it |
|---|---|
| `CLAUDE_CODE_OAUTH_TOKEN` | run `claude setup-token` on a machine with a browser (needs a Pro/Max plan). The token is valid for one year. |
| `TELEGRAM_BOT_TOKEN` | Telegram: talk to @BotFather → `/newbot` |
| `X_CONSUMER_KEY`, `X_CONSUMER_SECRET`, `X_ACCESS_TOKEN`, `X_ACCESS_TOKEN_SECRET` | developer.x.com → your app → "Keys and tokens". The app needs Read permission. Generate the access token for your own account. Buy API credits (pay-per-use). |
| `TWITTERAPI_IO_KEY` | only for `xsearch`: sign in at twitterapi.io (Google), the key is on the dashboard. New accounts get up to $1 of trial credits; top up there. |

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

## 4. Install (on the host)

```sh
sudo install -m 0755 /tmp/newsagent /usr/local/bin/ && sudo install -m 0644 /tmp/newsagent-*.service /tmp/newsagent-*.timer /etc/systemd/system/ && sudo systemctl daemon-reload
```

```sh
sudo install -d -m 0755 /etc/newsagent && sudo install -m 0600 /dev/null /etc/newsagent/secrets.env && sudoedit /etc/newsagent/secrets.env
```

Fill in `secrets.env` using `deploy/secrets.env.example` as a template. The file stays root-only because systemd reads it before dropping privileges.

Copy `deploy/config.example.json` to `/etc/newsagent/config.json` (mode 0644). Then set `telegram.chat_id`, replace or remove the `REPLACE_OR_REMOVE` entry in `x.accounts`, and adjust `llm.interests`. newsagent refuses to start while either placeholder is left.

## 5. First run and enable

```sh
sudo systemctl start newsagent-poll.service; journalctl -u newsagent-poll -n 50 --no-pager
```

```sh
sudo systemctl enable --now newsagent-poll.timer newsagent-digest.timer
```

Optional hourly mode (short updates 09:00–23:00). With `digest.each_item_once` (the default) each item still appears in one message only, so the 08:00 digest holds the overnight news and the 18:00 digest only what came in after the 17:00 update (often little or nothing); set it to `false` to make the dailies recap the hourly updates:

```sh
sudo systemctl enable --now newsagent-hourly.timer
```

Turn it off again with `sudo systemctl disable --now newsagent-hourly.timer`.

## Operations

- Logs: `journalctl -u newsagent-poll -u newsagent-digest -u newsagent-hourly -f`
- Send a digest now: `sudo systemctl start newsagent-digest.service`
- Data: `/var/lib/newsagent/newsagent.db` (SQLite; items are pruned 30 days after they were fetched; items without a publish date after a year, so they are not seen as new again)
- Renew `CLAUDE_CODE_OAUTH_TOKEN` yearly (`claude setup-token`). Until then, polls log `claude cli` errors.

## Config reference

| Key | Default | Meaning |
|---|---|---|
| `db_path` | `/var/lib/newsagent/newsagent.db` | SQLite database file |
| `timezone` | `UTC` | zone for times shown in digests |
| `max_age` | `48h` | ignore items published earlier than this; must be under 30 days (the retention) |
| `feeds` | `[]` | RSS/Atom feeds: `{"name": …, "url": …}`; names unique and not `hn` or `x`, URLs `http(s)://`. Add `"private": true` for a feed on a LAN/tailnet hostname (only for hosts you control); feeds given by IP address work without it. Only that feed may reach its private host: redirects from other feeds to it are refused |
| `hn.enabled` | `false` | read Hacker News top stories |
| `hn.top_n` | `30` | number of HN top stories to consider (1..500) |
| `x.enabled` | `false` | read X (needs the four `X_*` secrets) |
| `x.max_posts_per_poll` | `25` | 5..100, per request |
| `x.max_posts_per_day` | `200` | hard daily cap (UTC day) on billed reads |
| `x.min_interval` | `1h` | minimum time between X reads |
| `x.mentions` | `false` | read mentions of you; scored as direct messages, pinged only when they score at least `thresholds.urgent`, aren't duplicates and come from someone you follow (an account in `x.accounts` or `xsearch.accounts`, or an author seen in the home timeline or those feeds in the last 30 days); other mentions reach the digest at most |
| `x.accounts` | `[]` | usernames (without `@`) whose posts always go into the digest |
| `x.home_timeline` | `true` | read the home timeline |
| `x.exclude_replies` | `false` | skip replies in the home timeline and the `x.accounts` feeds |
| `xsearch.enabled` | `false` | read X accounts through twitterapi.io search instead of (or besides) the official API; needs `TWITTERAPI_IO_KEY` |
| `xsearch.accounts` | — | usernames (without `@`) to read, 1..100; one search covers many accounts |
| `xsearch.always_digest` | `[]` | subset of `xsearch.accounts` whose posts always go into the digest (like `x.accounts`); the others are scored normally. An account can't be in both `x.accounts` and `xsearch.accounts` |
| `xsearch.exclude_replies` | `false` | skip replies |
| `xsearch.include_reposts` | `true` | include plain reposts (like bell notifications): shown as "@account reposted @author: …", linked to the original post |
| `xsearch.min_interval` | `15m` | minimum time between searches |
| `xsearch.max_posts_per_day` | `2000` | safety cap on posts read per UTC day ($0.15 per 1,000) |
| `llm.claude_path` | `claude` | Claude Code CLI binary |
| `llm.home_dir` | `/var/lib/newsagent` | writable HOME for the CLI |
| `llm.model` | `claude-opus-5-5` | Claude model for scoring and digests |
| `llm.score_effort` / `llm.digest_effort` | `low` / `medium` | Claude effort levels; the check before each ping uses `score_effort` |
| `llm.interests` | — (required) | what you care about; Claude scores every item against it |
| `llm.examples` | `[]` | up to 20 past items with the score you wanted, e.g. `[{"title": "Linux 7.0 released", "score": 7}]`; shown to Claude in every scoring call to calibrate the scale. Scores are on Claude's own scale, before `thresholds.bias`: don't copy stored scores of a biased source, or the bias counts twice. Titles: 1–200 characters, no control characters; scores 0–10 |
| `digest.each_item_once` | `true` | every item appears in one message only; `false`: the 08:00/18:00 digests also repeat what hourly updates showed since the previous daily |
| `thresholds.urgent` / `thresholds.digest` | `9` / `6` | minimum score for a ping / a digest line |
| `thresholds.max_urgent_per_poll` | `3` | cap on pings per poll; items vetoed by the check before pinging don't count, but at most twice this many items are checked per poll |
| `thresholds.never_ping` | `[]` | sources whose items reach the digest but never ping: `hn`, `x` (both X sources) or a feed name |
| `thresholds.bias` | `{}` | per-source nudge added to Claude's score, e.g. `{"hn": -1, "LWN": 1}`: keys `hn`, `x` (both X sources, not mentions) or a feed name, values -2..2. The result is clamped to 0–10 and counts for both thresholds, so a +1 source pings from Claude's 8 (with `urgent` 9); the check before each ping still applies, and `never_ping` still wins |
| `thresholds.max_ping_age` | `12h` | items published longer ago never ping (they can still reach the digest); X reposts count from when the original was posted, items without a publish date from when they were fetched; must be > 0. Pings also stop 24 hours after an item was fetched, whatever this is |
| `telegram.chat_id` | — (required) | chat to send to: a number (negative for groups) or `@channelname` |

The digest schedules live in `newsagent-digest.timer` and `newsagent-hourly.timer` (`OnCalendar=`). The poll timer runs at :07/:22/:37/:52, off the full and half hour, when twitterapi.io searches are most likely to fail.
