# newsagent

Reads tech news and X for you, has Claude rate every item against your interests, and sends what matters to Telegram.

- ⚡ **Urgent pings:** a story you must know about now, right away.
- 📰 **Digests:** the notable rest, twice a day in short themed sections (optional hourly updates in between).
- ⚠️ **Alarms:** a message when something stops newsagent (usage limit, X credits, access denied, daily cap).

It runs on a Linux host with systemd and uses your Claude subscription through the Claude Code CLI (`claude -p`), so there are no API credit costs; usage counts against your plan's limits.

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
| 🕐 Hourly update | 09:00–23:00, not 18:00 (optional) | like the digest, only what no message showed yet |
| ⚠️ Alarm | while a problem lasts | repeated every 6 hours (the daily cap once per day) |

Each item appears in one message only. Every post of the accounts in `x.accounts` and `xsearch.always_digest` goes into the digest.

## How it works

```
every 15 min   newsagent poll     fetch → store → score with Claude → ping
08:00, 18:00   newsagent digest   group notable items → send
hourly         newsagent hourly   the same, only what's new (optional)
every minute   newsagent feedback read your 👍/👎 votes (optional)
```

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

## Setup

See [docs/setup.md](docs/setup.md): credentials, the Claude Code CLI, build, install, first run, and the full config reference.

## Build and test

```sh
make test && make build
```
