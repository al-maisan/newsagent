# newsagent

[![Release](https://img.shields.io/github/v/release/al-maisan/newsagent)](https://github.com/al-maisan/newsagent/releases/latest)
[![Go version](https://img.shields.io/github/go-mod/go-version/al-maisan/newsagent)](go.mod)

Reads tech news and X for you, has Claude rate every item against your interests, and sends what matters to Telegram. For one person who wants to stay up to date without scrolling feeds.

You describe what you care about in plain words. Every 15 minutes newsagent fetches Hacker News, RSS/Atom feeds and X, and Claude scores each new item 0–10. You only get messages about items that score high enough.

It is one Go binary with a SQLite file, run by systemd timers on a Linux host. It uses your Claude subscription through the Claude Code CLI (`claude -p`), so there are no API credit costs; usage counts against your plan's limits.

## Demo

A ping, sent right away (the news items here are made up):

> ⚡ **Critical OpenSSH bug allows login without a key; patch released**<br>
> Critical OpenSSH bug allows login without a key; patch released.<br>
> [Sample](https://example.org/news/1)

A digest, sent twice a day:

> 📰 **News digest** · Sat 26 Dec 14:35
>
> **Security**<br>
> • Critical OpenSSH bug allows login without a key; patch released. [Sample](https://example.org/news/1)
>
> **Open source**<br>
> • Go 1.28 released with faster garbage collector. [Sample](https://example.org/news/2)<br>
> • Linux kernel drops support for a 30-year-old architecture. [Sample](https://example.org/news/3)

An item that scored 2 ("Ten gaming headsets compared") was stored and never sent.

## What you get

| Message | When | Rule (defaults) |
|---|---|---|
| ⚡ Ping | right away | scores 9 or more, passes a second check by Claude, published in the last 12 hours; at most 3 per poll |
| 💬 Mention | right away | like a ping, for an X post that mentions you, from someone you follow |
| 📰 Digest | 08:00 and 18:00 (Europe/Istanbul) | scores 6 or more, grouped into themes |
| 🕐 Hourly update | 09:00–23:00, not 18:00 (optional) | like the digest, only what is new |
| ⚠️ Alarm | while a problem lasts | e.g. usage limit hit, X credits used up, a source keeps failing; repeated every 6 hours |

By default each item is in one digest or hourly update only. A pinged item is also listed in the next one, unless Claude leaves it out as a repeat. You can also pick X accounts whose posts go into the digest whatever they score, set quiet hours, and tune the scoring with 👍/👎 votes.

## Sources

| Source | What it reads | Cost |
|---|---|---|
| Hacker News | top stories | free |
| RSS/Atom | any feed you list | free |
| X (official API) | your mentions, posts of accounts you pick, your home timeline | pay per post read |
| X via SocialData | posts and reposts of accounts you pick | about $3/month for ~10 accounts (unofficial service, not licensed by X) |

## Quick start

Try it without any account. You need Go 1.27.4 or newer. Get and build it:

```sh
git clone https://github.com/al-maisan/newsagent && cd newsagent && make build
```

Write a small config:

```sh
printf '{\n  "hn": {"enabled": true},\n  "llm": {"interests": "Linux, Go, security, AI"},\n  "telegram": {"chat_id": "123456789"}\n}\n' > /tmp/newsagent.json
```

Check it. `check` only reads the config and the secrets (no database, no network), so dummy secrets are enough. It prints `config OK`:

```sh
CLAUDE_CODE_OAUTH_TOKEN=dummy TELEGRAM_BOT_TOKEN=dummy ./newsagent -config /tmp/newsagent.json check
```

To run it for real you need a Telegram bot, a Claude Pro or Max plan, and a Linux host with systemd. [Setup](docs/setup.md) walks you through it, one command per step.

## Documentation

| Page | What is in it |
|---|---|
| [Setup](docs/setup.md) | credentials, Claude Code CLI, build or download, install, first run, upgrade |
| [Configuration](docs/configuration.md) | secrets, changing the config, every key with its default, world news feeds |
| [Operations](docs/operations.md) | all commands, logs, status, schedule, backup and restore, troubleshooting |
| [Feedback](docs/feedback.md) | turn on 👍/👎 votes, and the fine print |
| [How it works](docs/how-it-works.md) | scoring, pings, digests, X, alarms, [safety](docs/how-it-works.md#safety), reliability |

## Contributing

Before you open a pull request, run what CI runs (format check, `go vet`, tests with the race detector, build):

```sh
make ci
```

The tests need no network and no accounts: local fakes stand in for the sources, the Claude CLI and Telegram. Keep the docs in step with the code: config keys in [docs/configuration.md](docs/configuration.md), behaviour in [docs/how-it-works.md](docs/how-it-works.md).

## License

Copyright (C) 2026 Muharem Hrnjadovic. newsagent is free software: you can redistribute it and/or modify it under the terms of the [GNU Affero General Public License](LICENSE) as published by the Free Software Foundation, either version 3 of the License, or (at your option) any later version (`AGPL-3.0-or-later`). It comes without any warranty.

The binary also contains other projects' code, under their own licenses: [THIRD_PARTY_LICENSES](THIRD_PARTY_LICENSES).
