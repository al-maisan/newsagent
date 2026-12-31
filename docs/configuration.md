# Configuration

Two files, both in `/etc/newsagent/` on the host:

- `config.json`: all settings. Template: [`deploy/config.example.json`](../deploy/config.example.json).
- `secrets.env`: the secrets. Template: [`deploy/secrets.env.example`](../deploy/secrets.env.example).

The smallest useful config says what you care about, where to send it, and one source:

```json
{
  "hn": {"enabled": true},
  "llm": {"interests": "Linux, Go, security, AI"},
  "telegram": {"chat_id": "123456789"}
}
```

- [Secrets](#secrets)
- [Changing the config](#changing-the-config)
- [Config reference](#config-reference)
- [World news (optional)](#world-news-optional)

## Secrets

newsagent reads secrets from environment variables only, never from `config.json`. Under systemd they come from `secrets.env`. Where to get them: [Credentials](setup.md#1-credentials).

| Variable | Needed |
|---|---|
| `CLAUDE_CODE_OAUTH_TOKEN` | always |
| `TELEGRAM_BOT_TOKEN` | always |
| `X_CONSUMER_KEY`, `X_CONSUMER_SECRET`, `X_ACCESS_TOKEN`, `X_ACCESS_TOKEN_SECRET` | when `x.enabled` is `true` |
| `SOCIALDATA_API_KEY` | when `xsearch.enabled` is `true` |

Edit them with `sudoedit /etc/newsagent/secrets.env`. The next run uses the new values.

## Changing the config

Edit a copy:

```sh
cp /etc/newsagent/config.json /tmp/newsagent-config.json && ${EDITOR:-nano} /tmp/newsagent-config.json
```

Then apply it:

```sh
sudo /usr/local/sbin/newsagent-apply-config /tmp/newsagent-config.json
```

`newsagent-apply-config` runs `newsagent check` on the copy with the live secrets. If the check passes, it saves the old config as `config.json.bak-YYYYMMDD-HHMMSS` and replaces the live one in one step. If not, it prints the errors and leaves the live config as it is. The next run uses the new config; there is nothing to restart.

## Config reference

Keys are written `block.key`: `hn.enabled` is `{"hn": {"enabled": …}}`. Unknown keys are an error. Times are strings with units `h`, `m` or `s`, like `"30m"` or `"48h"` (there is no unit for days).

You will most likely change `llm.interests`, `feeds`, `x.*` or `xsearch.*`, `timezone`, `thresholds.*` and `telegram.feedback`.

| Key | Default | Meaning |
|---|---|---|
| `db_path` | `/var/lib/newsagent/newsagent.db` | SQLite database file |
| `backup_dir` | `<dir of db_path>/backups` (resolved to an absolute path) | directory where `newsagent backup` writes timestamped copies; must be absolute and inside the database directory (the default `/var/lib/newsagent` is the services' `StateDirectory`) |
| `backup_keep` | `0` | how many backups `newsagent backup` keeps (`0`: all); after a new one was written, the oldest are deleted. Only files named like its own backups are ever deleted |
| `timezone` | `UTC` | zone for times shown in digests and for `thresholds.quiet_hours`; the timers have their own (see [Schedule](operations.md#schedule)) |
| `max_age` | `48h` | ignore items published earlier than this; must be under 30 days (the retention) |
| `feeds` | `[]` | RSS/Atom feeds: `{"name": …, "url": …}`; names unique and not `hn` or `x`, URLs `http(s)://`. Add `"private": true` for a feed on a LAN/tailnet hostname (only for hosts you control); feeds given by IP address work without it. Only that feed may reach its private host: redirects from other feeds to it are refused. Add `"region": "brics"` or `"region": "world"` to put a feed into the BRICS quota (see `digest.brics_share`); a `world` feed needs at least one `brics` feed |
| `hn.enabled` | `false` | read Hacker News top stories |
| `hn.top_n` | `30` | number of HN top stories to consider (1..500) |
| `x.enabled` | `false` | read X (needs the four `X_*` secrets) |
| `x.max_posts_per_poll` | `25` | 5..100, per request |
| `x.max_posts_per_day` | `200` | at least `x.max_posts_per_poll`: hard daily cap (UTC day) on billed reads, including the posts that read posts quote, reply to or repost |
| `x.min_interval` | `1h` | minimum time between X reads |
| `x.mentions` | `false` | read mentions of you; scored as direct messages, pinged only when they score at least `thresholds.urgent`, aren't duplicates and come from someone you follow (an account in `x.accounts` or `xsearch.accounts`, or an author seen in the home timeline or those feeds in the last 30 days); other mentions reach the digest at most |
| `x.accounts` | `[]` | at most 100 usernames (without `@`) whose posts go into the digest whatever they score |
| `x.home_timeline` | `true` | read the home timeline |
| `x.exclude_replies` | `false` | skip replies in the home timeline and the `x.accounts` feeds |
| `xsearch.enabled` | `false` | read X accounts through [SocialData](https://docs.socialdata.tools/reference/get-search-results/) search instead of (or besides) the official API; needs `SOCIALDATA_API_KEY` |
| `xsearch.accounts` | — | usernames (without `@`) to read, 1..100; one search covers many accounts |
| `xsearch.always_digest` | `[]` | subset of `xsearch.accounts` whose posts always go into the digest (like `x.accounts`; see `digest.always_min_score`); the others are scored normally. An account can't be in both `x.accounts` and `xsearch.accounts` |
| `xsearch.exclude_replies` | `false` | skip replies |
| `xsearch.include_reposts` | `true` | include plain reposts (like bell notifications): shown as "@account reposted @author: …", linked to the original post |
| `xsearch.min_interval` | `15m` | minimum time between searches |
| `xsearch.max_posts_per_day` | `2000` | at least 20: safety cap on posts read per UTC day ($0.20 per 1,000). Searches that find nothing are not counted: 3 per hour are free, the others cost $0.0002 each |
| `xsearch.max_articles_per_day` | `50` | X Articles read per UTC day ($0.002 each, on top of the posts); `0`: none. When a post or repost is only a link to an article, its title and the start of its text are used instead of the link. Above the limit, such posts keep only the link |
| `llm.claude_path` | `claude` | Claude Code CLI binary |
| `llm.home_dir` | `/var/lib/newsagent` | writable HOME for the CLI |
| `llm.model` | `claude-opus-5-5` | Claude model for scoring, the check before a ping and digests |
| `llm.score_model` | `""` | another model for scoring only (most of the calls), e.g. a cheaper one; empty: `llm.model`. Compare with `newsagent eval` before switching |
| `llm.score_effort` / `llm.digest_effort` | `low` / `medium` | Claude effort levels: `low`, `medium`, `high`, `xhigh` or `max`; the check before each ping uses `score_effort` |
| `llm.interests` | — (required) | what you care about; Claude scores every item against it |
| `llm.examples` | `[]` | up to 20 past items with the score you wanted, e.g. `[{"title": "Linux 7.0 released", "score": 7}]`; shown to Claude in every scoring call to calibrate the scale. Scores are on Claude's own scale, before `thresholds.bias`: don't copy stored scores of a biased source, or the bias counts twice. Titles: 1–200 characters, no control characters; scores 0–10 |
| `llm.score_batch` | `25` | items per scoring call, 5..50; X posts and other sources are scored in separate batches. Up to 200 items are scored per poll |
| `filter.drop` | `[]` | words or phrases (any case, whole words, at most 200, 2..100 characters each) whose items are never sent to Claude; they are stored with score -1 and never ping or reach the digest. Never applies to mentions or to posts that always go into the digest |
| `digest.each_item_once` | `true` | every item appears in one message only; `false`: the 08:00/18:00 digests also repeat what hourly updates showed since the previous daily |
| `digest.brics_share` | `70` | 1..100: minimum percent of BRICS items among the items of `brics` and `world` feeds that digests showed in the last 24 hours (the next digest included); world items over the rest stay pending. Only applies when a feed has `"region": "world"` (see [World news](#world-news-optional)) |
| `digest.near_misses` | `0` | 0..10: how many items that scored 1-2 points below `thresholds.digest` each daily digest shows at its end, picked at random, for you to vote on (`/good 14`). Needs `telegram.feedback`; `0`: off. See [Feedback](how-it-works.md#feedback) |
| `digest.always_min_score` | `0` | 0..`thresholds.digest`: minimum score for a digest line of a post from `x.accounts` or `xsearch.always_digest`; `0`: none, all of them are shown. Try `4`: Claude gives unclear posts a 3. Above 0, a post waits until it is scored; one that scoring gave up on is shown. Mentions of you and pings are not affected |
| `thresholds.urgent` / `thresholds.digest` | `9` / `6` | 0..10: minimum score for a ping / a digest line |
| `thresholds.max_urgent_per_poll` | `3` | cap on pings per poll; items vetoed by the check before pinging don't count, but at most twice this many items are checked per poll |
| `thresholds.never_ping` | `[]` | sources whose items reach the digest but never ping: `hn`, `x` (both X sources) or a feed name |
| `thresholds.bias` | `{}` | per-source nudge added to Claude's score, e.g. `{"hn": -1, "LWN": 1}`: keys `hn`, `x` (both X sources, not mentions) or a feed name, values -2..2. The result is clamped to 0–10 and counts for both thresholds, so a +1 source pings from Claude's 8 (with `urgent` 9); the check before each ping still applies, and `never_ping` still wins |
| `thresholds.max_ping_age` | `12h` | items published longer ago never ping (they can still reach the digest); X reposts count from when the original was posted, items without a publish date from when they were fetched; must be > 0. Pings also stop 24 hours after an item was fetched, whatever this is |
| `thresholds.quiet_hours` | off | e.g. `{"from": "23:00", "to": "07:00"}` (in `timezone`, may span midnight): pings in this time arrive without a sound. None is delayed; digests and alarms are not affected |
| `thresholds.rescore_hn_points` / `thresholds.rescore_x_likes` | `200` / `0` | an item that scored below `thresholds.digest` is scored once more when it had fewer than this many HN points / X likes when scored and a later fetch shows at least that many (within 48 hours of its first fetch; `0`: off). A re-scored item can reach the digest but never pings. Engagement numbers only go up. X posts are rarely fetched twice (only new posts are read; a known post mostly comes back through a repost), so X likes mostly stay at their first value and `rescore_x_likes` will rarely fire |
| `telegram.chat_id` | — (required) | chat to send to, in quotes: a number (negative for groups) or `@channelname` |
| `telegram.feedback` | `false` | add 👍/👎 buttons, read your taps on them, 👍/👎 reactions and `/good`/`/bad` replies on pings (and digest messages with at most 3 items), number digest lines for `/good 3 7` / `/bad 5` votes and use them in scoring (see [Feedback](feedback.md)); needs a private `chat_id` (a positive number), a bot token **only newsagent uses** and `newsagent-feedback.timer` |
| `alarms.poll_after` | `1h` | alarm when no poll has succeeded, or Claude calls have kept failing, for this long (`0`: off, then a broken Claude CLI only shows in `newsagent status` and the log); repeated every 6 hours until a poll succeeds; checked by poll, digest and the watchdog timer |
| `alarms.digest_after` | `26h` | alarm when no daily digest has succeeded for this long (`0`: off; hourly updates tracked separately); repeated every 6 hours until a daily digest succeeds; checked by poll, digest and the watchdog timer |
| `alarms.source_failures` | `3` | alarm when a source's fetch fails this many times in a row (`0`: off); cleared when it succeeds. Polls that skip the source (`min_interval`, daily cap) do not count |
| `alarms.quiet_after` | `72h` | warn when a feed or X account that used to bring items regularly has brought nothing new for this long (at least `24h`; `0`: off), or for three times its longest gap of the last 30 days if that is more (see [Alarms](how-it-works.md#alarms)) |
| `alarms.heartbeat_url` | `""` | optional http(s) URL requested after every successful poll or digest, for external host-down monitoring; must resolve to a public address |

## World news (optional)

Adds geopolitics and economy news from news agencies: at least 70% from BRICS countries, at most 30% from the rest of the world. The feeds below were checked in December 2026; Reuters, AP and AFP have no public feeds, Xinhua's feeds stopped in 2018, and Business Standard blocks servers (403).

1. Open a copy of the config, as in [Changing the config](#changing-the-config).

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

5. Save and apply the copy (a missing comma shows as `parse config: …`).

6. Run one poll and check its log; it shows `fetched` lines for the new feeds:

   ```sh
   sudo systemctl start newsagent-poll.service; sudo journalctl -u newsagent-poll -n 50 --no-pager
   ```

These feeds add a few hundred items a day, so scoring uses more of your plan; `filter.drop` can cut obvious noise.
