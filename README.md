# newsagent

[![Release](https://img.shields.io/github/v/release/al-maisan/newsagent)](https://github.com/al-maisan/newsagent/releases/latest)
[![Go version](https://img.shields.io/github/go-mod/go-version/al-maisan/newsagent)](go.mod)

Reads tech news and X for you, has Claude rate every item against your interests, and sends what matters to Telegram. For one person who wants to stay up to date without scrolling feeds.

You describe what you care about in plain words. newsagent then fetches Hacker News, RSS/Atom feeds and X every 15 minutes, lets Claude score each item 0–10, and only messages you about the ones that score high enough. It is one Go binary with a SQLite file, run by systemd timers.

- ⚡ **Urgent pings:** a story you must know about now, right away.
- 📰 **Digests:** the notable rest, twice a day in short themed sections (optional hourly updates in between).
- ⚠️ **Alarms:** a message when something stops newsagent (usage limit, X credits, access denied, daily cap).

It runs on a Linux host with systemd and uses your Claude subscription through the Claude Code CLI (`claude -p`), so there are no API credit costs; usage counts against your plan's limits.

**Contents:** [Demo](#demo) · [Quick start](#quick-start) · [Install](#install) · [Usage](#usage) · [Configuration](#configuration) · [Sources](#sources) · [What you get](#what-you-get) · [How it works](#how-it-works) · [Safety in short](#safety-in-short) · [Troubleshooting](#troubleshooting) · [Contributing](#contributing)

## Demo

One poll and one digest, start to end. **This comes from a test harness with fakes, not from the `newsagent` binary, so you can't repeat it with the binary:** the binary always talks to `api.telegram.org`. The harness called `run()`, the same function `main` calls, with a fake Telegram address; the harness is not in this repository. The fakes: a sample feed served on localhost, a small script in place of the Claude CLI (it returns fixed scores), and a fake Telegram server that prints what it receives. No real service was called. The log lines and message texts are real output of newsagent's poll and digest code. The lines between `--- Telegram sendMessage ---` and `---` are the message texts the fake Telegram server got (Telegram shows the HTML as bold text and links).

The `poll` run:

```
time=2026-12-26T14:35:18.281Z level=WARN msg="feed uses plain http: its content can be changed in transit" feed=Sample
time=2026-12-26T14:35:18.283Z level=INFO msg=fetched source=Sample items=5 new=5
time=2026-12-26T14:35:18.310Z level=INFO msg=scored items=5 scored=5
--- Telegram sendMessage ---
⚡ <b>Critical OpenSSH bug allows login without a key; patch released</b>
Critical OpenSSH bug allows login without a key; patch released.
<a href="https://example.org/news/1">Sample</a>
---
time=2026-12-26T14:35:18.335Z level=INFO msg="urgent sent" id=1 source=Sample score=9
```

The `digest` run:

```
time=2026-12-26T14:35:18.349Z level=WARN msg="feed uses plain http: its content can be changed in transit" feed=Sample
--- Telegram sendMessage ---
📰 <b>News digest</b> · Sat 26 Dec 14:35

<b>Security</b>
• Critical OpenSSH bug allows login without a key; patch released. <a href="https://example.org/news/1">Sample</a>

<b>Open source</b>
• Go 1.28 released with faster garbage collector. <a href="https://example.org/news/2">Sample</a>
• Linux kernel drops support for a 30-year-old architecture. <a href="https://example.org/news/3">Sample</a>

<b>AI</b>
• New open-weights model tops coding benchmark. <a href="https://example.org/news/4">Sample</a>
---
time=2026-12-26T14:35:18.377Z level=INFO msg="digest sent" items=4 repeats=0 sections=3
```

The feed had five made-up items. The fifth ("Ten gaming headsets compared") scored 2, so it was stored and never sent. A second poll right after fetched the same feed and found nothing new (`items=5 new=0`).

## Quick start

Try it without any account. This builds newsagent and checks a small config; `check` reads the config and the secrets and then stops (no database, no network), so dummy secrets are enough. You need Go 1.27.4 or newer (see `go.mod`).

```sh
git clone https://github.com/al-maisan/newsagent && cd newsagent && make build
```

```sh
printf '{\n  "hn": {"enabled": true},\n  "llm": {"interests": "Linux, Go, security, AI"},\n  "telegram": {"chat_id": "123456789"}\n}\n' > /tmp/newsagent.json
```

```sh
CLAUDE_CODE_OAUTH_TOKEN=dummy TELEGRAM_BOT_TOKEN=dummy ./newsagent -config /tmp/newsagent.json check
```

```
time=2026-12-26T14:37:58.397Z level=INFO msg="config OK" path=/tmp/newsagent.json feeds=0
```

To run it for real you need three things: a Telegram bot, the Claude Code CLI with a Pro or Max plan, and a Linux host with systemd. [docs/setup.md](docs/setup.md) walks through all of it, one command per step: credentials, the Claude Code CLI, build, install, first run, and the full config reference.

## Install

newsagent is one binary plus the systemd units and example files in [`deploy/`](deploy). The units and example files are only in this repository, so every way starts in a checkout:

```sh
git clone https://github.com/al-maisan/newsagent && cd newsagent
```

**1. Get the binary as `./newsagent` in the checkout.** Pick one way:

| Way | Notes |
|---|---|
| A. Release binary | Linux amd64 only; static binary; checksums are signed; no Go needed |
| B. `go install` | needs Go 1.27.4 or newer; static with `CGO_ENABLED=0`, as below |
| C. From source | needs Go 1.27.4 or newer; static binary |

A. Release binary: download the three files of the [latest release](https://github.com/al-maisan/newsagent/releases/latest) (`newsagent-<version>-linux-amd64`, `SHA256SUMS`, `SHA256SUMS.asc`) into the checkout. Import the maintainer's public key once:

```sh
curl -fsSL https://github.com/al-maisan.gpg | gpg --import
```

Check the signature and the checksum:

```sh
gpg --verify SHA256SUMS.asc SHA256SUMS && sha256sum -c SHA256SUMS
```

`gpg` must print `Good signature`, and its `using RSA key` line must show `753B6ECF2B458FF3D19D568C1E0A288397AE739E` (the `Primary key fingerprint:` line shows the same, with spaces). It also prints `WARNING: This key is not certified with a trusted signature!`. That is expected with a freshly imported key: the fingerprint is what you check. `sha256sum` must print `OK`. Then switch the checkout to the same version, so the files in `deploy/` match the binary, and give the file its name (put your version in place of `v0.9.0`):

```sh
VERSION=v0.9.0; git checkout "$VERSION" && install -m 0755 "newsagent-$VERSION-linux-amd64" newsagent
```

B. `go install`, with the checkout switched to the same version (put the [latest release](https://github.com/al-maisan/newsagent/releases/latest)'s version in place of `v0.9.0`). Without `CGO_ENABLED=0` the binary is dynamically linked and may not run on a host with an older C library:

```sh
VERSION=v0.9.0; git checkout "$VERSION" && GOBIN="$PWD" CGO_ENABLED=0 go install "github.com/al-maisan/newsagent/cmd/newsagent@$VERSION"
```

C. From source. This builds what is checked out, so the binary and `deploy/` always match (`main` after a fresh clone; `git checkout v0.9.0` first for a release):

```sh
make build
```

**2. Install the binary and the systemd units.** With the checkout on the host, run this in it (the "built on the host" command of [setup step 4](docs/setup.md#4-install-on-the-host)):

```sh
sudo install -m 0755 newsagent /usr/local/bin/ && sudo install -m 0755 deploy/newsagent-apply-config deploy/newsagent-notify-failure /usr/local/sbin/ && sudo install -m 0644 deploy/newsagent-*.service deploy/newsagent-*.timer /etc/systemd/system/ && sudo systemctl daemon-reload
```

If the checkout is on another machine, copy `newsagent` and `deploy/newsagent-*` to `/tmp/` on the host and use the first command of setup step 4 instead.

**3. First install only:** create the secrets and config files (the rest of [setup step 4](docs/setup.md#4-install-on-the-host)), then do the first run and enable the timers ([step 5](docs/setup.md#5-first-run-and-enable)). The host also needs the Claude Code CLI ([step 2](docs/setup.md#2-install-the-claude-code-cli-on-the-host)).

## Usage

```
newsagent [-config path] poll|digest|hourly|feedback|backup|eval|watchdog|status|check
```

| Command | What it does | Run by |
|---|---|---|
| `poll` | fetch all sources, store new items, score them with Claude, send urgent pings | `newsagent-poll.timer`, every 15 minutes |
| `digest` | group the notable items into a digest and send it | `newsagent-digest.timer`, 08:00 and 18:00 |
| `hourly` | like `digest`, only what no digest or hourly update showed yet (optional) | `newsagent-hourly.timer`, 09:00–23:00 except 18:00 |
| `feedback` | read your 👍/👎 votes from Telegram (optional; does nothing unless `telegram.feedback` is on) | `newsagent-feedback.timer`, every minute |
| `backup` | write a timestamped consistent copy of the SQLite database to `backup_dir` (optional) | `newsagent-backup.timer`, daily 03:30 |
| `eval` | replay the newest 200 scored items from the database through Score/Digest offline and print feedback agreement, ping/digest overlap, duplicate misses, and call/latency/cost estimates (no messages sent) | you |
| `watchdog` | check stale poll/digest alarms without running a poll or digest (detects dead timers) | `newsagent-watchdog.timer`, every 15 minutes |
| `status` | print last successful runs (poll, daily digest, hourly digest, feedback), pending backlogs, today's X and twitterapi.io reads, source health and last error | you |
| `check` | validate the config and the secrets, print `config OK` or the errors, and stop (no database, no network) | you |

- `-config` is the only flag. Default: `/etc/newsagent/config.json`.
- Exactly one command per run. newsagent does one run and exits; the systemd timers do the scheduling. The times are in the timer files (`OnCalendar=`, zone `Europe/Istanbul`); edit them to change the schedule.
- Exit code `0` on success, `1` on any error. Logs go to stderr (the journal under systemd).

On a host set up as in [docs/setup.md](docs/setup.md), send a digest now:

```sh
sudo systemctl start newsagent-digest.service
```

Follow the logs:

```sh
sudo journalctl -u newsagent-poll -u newsagent-digest -u newsagent-hourly -u newsagent-feedback -u newsagent-backup -u newsagent-watchdog -f
```

## Configuration

Two files, both under `/etc/newsagent/` on the host:

- `config.json`: all settings. Start from [`deploy/config.example.json`](deploy/config.example.json). Unknown keys are an error.
- `secrets.env`: the secrets, read from the environment (never from `config.json`). Template: [`deploy/secrets.env.example`](deploy/secrets.env.example).

The smallest useful config says what you care about, where to send it, and one source:

```json
{
  "hn": {"enabled": true},
  "llm": {"interests": "Linux, Go, security, AI"},
  "telegram": {"chat_id": "123456789"}
}
```

Secrets (environment variables):

| Variable | Needed |
|---|---|
| `CLAUDE_CODE_OAUTH_TOKEN` | always (from `claude setup-token`) |
| `TELEGRAM_BOT_TOKEN` | always |
| `X_CONSUMER_KEY`, `X_CONSUMER_SECRET`, `X_ACCESS_TOKEN`, `X_ACCESS_TOKEN_SECRET` | when `x.enabled` is `true` |
| `TWITTERAPI_IO_KEY` | when `xsearch.enabled` is `true` |

The settings you will most likely change:

| Key | Default | Meaning |
|---|---|---|
| `llm.interests` | — (required) | what you care about, in plain words; Claude scores every item against it |
| `telegram.chat_id` | — (required) | chat to send to: a number or `@channelname` |
| `hn.enabled` | `false` | read Hacker News top stories |
| `feeds` | `[]` | RSS/Atom feeds: `{"name": …, "url": …}` |
| `x.enabled` / `xsearch.enabled` | `false` / `false` | read X through the official API / through twitterapi.io |
| `timezone` | `UTC` | zone for times shown in digests |
| `llm.model` | `claude-opus-5-5` | Claude model for scoring and digests |
| `thresholds.urgent` / `thresholds.digest` | `9` / `6` | minimum score for a ping / a digest line |
| `telegram.feedback` | `false` | 👍/👎 votes that tune the scoring |

Every key, with its default and limits: [config reference](docs/setup.md#config-reference).

## Sources

| Source | What it reads | Cost |
|---|---|---|
| Hacker News | top stories | free |
| RSS/Atom | any feed you list | free |
| X (official API) | your mentions, posts of accounts you pick, your home timeline | pay per post read |
| X via twitterapi.io | posts and reposts of accounts you pick | about $2/month for ~10 accounts (unofficial service, not licensed by X) |

## What you get

| Message | When | Rule (defaults) |
|---|---|---|
| ⚡ Ping | right away | scores 9 or more, passes a second check, published in the last 12 hours; at most 3 per poll |
| 💬 Mention | right away | a mention of you that scores 9 or more and comes from someone you follow |
| 📰 Digest | 08:00 and 18:00 (Europe/Istanbul) | scores 6 or more, grouped into themes |
| 🕐 Hourly update | 09:00–23:00, not 18:00 (optional) | like the digest, only what no digest or hourly update showed yet |
| ⚠️ Alarm | while a problem lasts | repeated every 6 hours (the daily cap once per day) |

By default each item appears in one digest or hourly update only. An item that was pinged is also listed in the next digest or hourly update, whichever runs first within 36 hours, unless Claude leaves it out as a repeat (see the [demo](#demo)). Every post of the accounts in `x.accounts` and `xsearch.always_digest` goes into the digest.

## How it works

```
every 15 min   newsagent poll     fetch → store → score with Claude → ping
08:00, 18:00   newsagent digest   group notable items → send
hourly         newsagent hourly   the same, only what's new (optional)
every minute   newsagent feedback read your 👍/👎 votes (optional)
```

```mermaid
flowchart LR
  S["Hacker News, RSS/Atom, X"] -->|"poll: fetch"| DB[("SQLite")]
  DB <-->|"poll: score 0 to 10"| C["Claude Code CLI"]
  DB -->|"poll: score 9+"| K["Second check"]
  K <-->|"one item alone"| C
  K -->|"passed"| P["Ping"]
  DB -->|"digest, hourly: score 6+ and always-digest posts"| D["Digest"]
  D <-->|"group into themes"| C
  P --> T["Telegram"]
  D --> T
  T -.->|"feedback: your votes"| DB
```

Claude is called in three places: to score, for the second check before a ping, and to group a digest. Posts of the accounts in `x.accounts` and `xsearch.always_digest` go into the digest whatever their score.

1. **Fetch:** new items from all sources go into SQLite. The same story from several sources is stored once.
2. **Score:** Claude rates each item 0–10 against `llm.interests`, in small batches. It is told what each score leads to, and sees each item's source, author, link domain and age.
3. **Ping:** before a ping, a second short Claude call looks at the item alone. It pings only if the item must interrupt you now and its text doesn't try to steer the rating.
4. **Digest:** Claude groups the notable items into themed sections and leaves out stories that already went out.

Feeds can carry a region (`brics` or `world`): each digest then shows at least 70% BRICS items among them (`digest.brics_share`; a ready-made list of news agency feeds is in [docs/setup.md](docs/setup.md#world-news-optional)).

You can tune the scoring with example scores (`llm.examples`), a per-source nudge (`thresholds.bias`), a keyword filter (`filter.drop`) and, optionally, your 👍/👎 votes in Telegram (buttons under each ping, or messages like `/good 3 7` or `/good 3, 7` to vote on single digest lines; lines are numbered straight through all messages of a digest).

All the details (scoring, pings, digests, X, feedback, safety, reliability, costs): [docs/how-it-works.md](docs/how-it-works.md).

## Safety in short

- Links in messages always come from the fetched data, never from model output. URLs inside titles and summaries are defanged, so only the source link is clickable.
- Feed text is untrusted: it can't make an item ping on its own (second check, mention rules, `thresholds.never_ping`).
- An item whose text tries to steer the rating never pings, and the rest of its batch is scored again without it. Claude's duplicate flag counts only for similar titles.
- newsagent never connects to private or internal addresses, except feeds you mark `"private": true` or give by IP address.
- The Claude CLI runs with every tool disabled and a clean environment.
- Secrets come from the environment only, never from the config file. On the host they live in a root-only file, and the systemd units run newsagent as an unprivileged dynamic user with sandboxing options set.

More: [Safety](docs/how-it-works.md#safety) and [Reliability](docs/how-it-works.md#reliability).

## Troubleshooting

Run `check` first: it lists the config problems it finds. On the host, a bare `newsagent check` has no secrets in its environment and always reports both tokens as missing, so run it with the secrets file. To make a config edit, validate and install a candidate copy with `sudo /usr/local/sbin/newsagent-apply-config /tmp/newsagent-config.json` (see [Changing the config](docs/setup.md#changing-the-config)); it checks with the secrets first and leaves the live config untouched if the check fails:

```sh
sudo systemd-run --quiet --pipe --wait -p EnvironmentFile=/etc/newsagent/secrets.env /usr/local/bin/newsagent check
```

These are real messages:

| Message | What to do |
|---|---|
| `read config: open /etc/newsagent/config.json: no such file or directory` | create the config, or pass `-config path` |
| `parse config: json: unknown field "…"` | a key is misspelled or in the wrong block; compare with the [config reference](docs/setup.md#config-reference) |
| `CLAUDE_CODE_OAUTH_TOKEN is missing (run: claude setup-token)` or `TELEGRAM_BOT_TOKEN is missing` | the secrets are not in the environment (use the command above); under systemd they come from `/etc/newsagent/secrets.env` |
| `x.accounts: "REPLACE_OR_REMOVE" is not a valid username (no @)` or `telegram.chat_id "REPLACE_WITH_CHAT_ID" must be a number or @channelname` | a placeholder of the example config is still there |
| `claude cli` errors in the poll log | the Claude Code CLI is missing or its token ran out (it is valid for one year); see [setup step 2](docs/setup.md#2-install-the-claude-code-cli-on-the-host) and [Operations](docs/setup.md#operations) |

## Contributing

Before you open a pull request, run the tests (with the race detector), `go vet` and a build:

```sh
make test && make vet && make build
```

The tests need no network and no accounts: the sources, the Claude CLI and Telegram are replaced by local fakes. Keep the docs in step with the code: [docs/setup.md](docs/setup.md) for config keys, [docs/how-it-works.md](docs/how-it-works.md) for behaviour.
