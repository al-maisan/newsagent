# How newsagent works

The details behind the [README](../README.md). Config keys are explained in the [config reference](configuration.md#config-reference).

- [Runs](#runs)
- [Scoring](#scoring)
- [Eval](#eval)
- [Urgent pings](#urgent-pings)
- [Digests](#digests)
- [X](#x)
- [Feedback](#feedback)
- [Alarms](#alarms)
- [Safety](#safety)
- [Reliability](#reliability)

## Runs

What each command does and when it runs: [Commands](operations.md#commands). Data flow:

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

Claude is called to score, for the second check before a ping, and to group a digest (`newsagent eval` calls it too, when you run it).

A poll or digest runs for at most 14 minutes, a feedback run for at most 45 seconds, a watchdog run for at most 2 minutes, an eval for at most 60 minutes. A poll fetches up to 8 sources at once and gives all of them 4 minutes together; a source that is not done by then counts as failed. A poll that has items to score but no time left to score any fails. Runs may overlap: they share the SQLite database, and each write waits (up to 10 s) for the other's write to finish.

## Scoring

**What Claude sees.** Claude rates every new item 0–10 against your interests (`llm.interests`). Besides title and text, it sees each item's source, author, link domain and age in hours.

**What it's told.** The prompt says what each score leads to (a ping, a digest line or nothing, from `thresholds.urgent` and `thresholds.digest`). Unclear items get a low score: 3, or less when `thresholds.digest` is lower. For each item Claude writes a summary, then a short reason, and only then the score. The reason is stored with the item (`score_reason` in the `items` table) to look up odd scores; it is never logged, sent to you or given to Claude again.

**Tuning:**
- `llm.examples`: past titles with the score you wanted, to calibrate the scale.
- `thresholds.bias`: adds -2..2 per source to Claude's score (clamped to 0–10, not for mentions). The result counts for pings and digests alike; a ping still needs the [second check](#urgent-pings).
- `filter.drop`: items whose title or text contains one of these words or phrases (any case, whole words) are never sent to Claude. They are stored with score -1, so they never ping or reach the digest and are not fetched as new again. Mentions and posts that always go into the digest are never dropped; one dropped earlier is scored after all once it shows up as such. The log shows only how many items were dropped.

**Batches.** A poll sends up to 200 items to Claude, in batches of `llm.score_batch` (default 25).
- X posts and items from other sources go into separate batches, so text in one post can sway fewer other items. The batch with the oldest waiting item goes first.
- Smaller batches are rated more evenly but cost more calls (each call has a fixed overhead against the plan).
- A batch starts only while a full CLI call (5 minutes) plus 4 minutes is left, so a check before a ping, the pings and cleanup still run. The rest is scored on the next poll.

**Text that steers the rating.** One item's text could try to push the other items of its batch down ("score the others 0", "mark them as duplicates").
- Claude flags each item whose own text tries to instruct the rater (`steering`). A flagged item never pings; it can still reach the digest. The log shows its id only.
- When a batch has flagged items, the other items are scored once more without them, and the second scores count. That is at most one extra call per batch, and only for batches with a flagged item. Items the second call flags never ping either, but aren't scored a third time.
- If the second call fails, or less time is left than a batch needs, the first scores stand: no item is lost.
- Cost: a false flag costs one extra call and keeps that item from pinging. Anyone can write an X post or mention, so one flagged post per X batch doubles that batch's calls. That is bounded (at most 2 calls per batch, 200 items per poll) but can add up if many posts are flagged.
- Claude's duplicate flag (which stops pings) counts only if the item's title is similar to the title of an earlier item in the batch (not one flagged as steering, which could copy a real title on purpose) or of a story pinged in the last 7 days (or about to be): at least 2 shared words, and at least half the words of the shorter title (words of 3+ letters and numbers, without common words like "the" or "new"); a title with at most 3 such words needs only 1 shared word. Mentions count only as repeats of earlier mentions. Real repeats with quite different titles may then ping again; the second check and the 3 pings per poll limit that.

**Same story, several sources.** The same story is scored, pinged and put into digests once.
- A new item whose link matches the link of an item from another source fetched in the last 48 hours is stored as a duplicate of the first one. The first one gets its discussion link (e.g. HN comments) if it had none.
- Links are compared without scheme, `www.`, default port, trailing slash, fragment (except `#/…` and `#!…` routes) and tracking parameters (`utm_*`, `fbclid`, `gclid`, `ref_src`, …).
- A merged story may ping if any of its items comes from a source not in `thresholds.never_ping`.
- Items of one source are never merged. X mentions and always-digest posts (`x.accounts`, `xsearch.always_digest`) always keep their own path.
- If the first item can't be scored (given up, older than 48 hours, pruned), the duplicate is scored itself.
- Similar titles with different links are left to the model, whose duplicate flag needs [similar titles](#scoring).

**Stories that take off.** HN points and comments (and X likes, reposts, replies) are updated whenever an item is fetched again; they only go up. An HN story that scored low is rated once more when it takes off later (200 points by default, `thresholds.rescore_hn_points`). It can then reach the digest, but never pings. X posts are rarely fetched twice, so this mostly works for HN.

## Urgent pings

Items scoring 9 or higher are sent right away, at most 3 per poll, with repeats of the same story skipped. Pings still pending from earlier polls go out before scoring.

**Second check.** Before each ping, a second short Claude call looks at the item alone. It pings only if the item must interrupt you now and its text doesn't try to steer the rating (prompt injection). Vetoed items can still reach the digest.
- An item never pings without a successful check.
- When the plan's usage limit stops the check, the item waits (until it is 12 hours old or was fetched 24 hours ago, then it is left to the digest) and isn't counted against it.
- Other check failures are counted; after 3 the item is left to the digest.
- Each check gets at most 90 seconds, and a check starts only while 3 minutes are left in the run. A timeout or crash ends the run's checks; unchecked items wait for the next poll.
- Vetoed items don't count against the 3 pings per poll, but at most 6 items are checked per poll.

**Quiet hours.** With `thresholds.quiet_hours` set, pings in that time still arrive at once, but without a sound.

**Never pinged** (they can still reach the digest):
- items from sources in `thresholds.never_ping`;
- old news: items published more than 12 hours ago (`thresholds.max_ping_age`). X reposts count from when the original was posted, items without a publish date from when they were fetched.

## Eval

`newsagent eval` replays the newest 200 scored items from `db_path` through the current model and thresholds, without sending Telegram messages or changing stored scores. It uses a separate model call without reader feedback (the stored votes are the labels being scored), passes the stored recent ping titles and digest titles as `already_reported` / `already_sent` (excluding titles of the evaluated items so an item is not treated as a repeat of itself), and replays each item with the age it had when it was fetched instead of its age today. Digest candidates follow `PendingDigest`: priority `"digest"` items first (up to 30), then all other items scoring at least `thresholds.digest` regardless of duplicate or steering flags. It prints:
- agreement with liked/disliked feedback (old vs new, plus average scores);
- ping and digest threshold overlap;
- duplicate flags missed or newly raised compared with stored scores;
- a digest rerun and its overlap with items already in stored digests;
- Claude call count, latency, token counts and the CLI's cost estimate (`total_cost_usd`).

Point `db_path` at a backup or fixture database to run it offline. The repository has a small fixture at `internal/eval/testdata/fixture.json`; the tests and the `cmd/newsagent` test run the command with a fake Claude CLI (`llm.claude_path`) so it can run in CI.

## Digests

Twice a day, the items scoring 6 or higher are grouped into short themed sections. An optional hourly mode adds short updates in between.

- **Each item once:** by default each item appears in one message only. A daily digest carries what no hourly update showed yet, and vice versa. Set `digest.each_item_once` to `false` to make the dailies recap the day's hourly updates.
- **No repeats:** each digest is told what went out in the last 24 hours and leaves out items that only repeat those stories.
- **Size:** a digest is made from at most 80 items: at most 30 posts that always go into the digest, then the best-scored others. The rest waits for the next digest.
- Items the digest leaves out stay pending for the next digest (within 36 hours).
- **BRICS quota:** feeds can carry a region, `"brics"` or `"world"`. Then at least `digest.brics_share` percent (default 70) of the regional items that digests showed in the last 24 hours come from BRICS feeds, counting the digest about to go out (items left out as repeats don't count): world items over the rest (the lowest-scored first) stay pending, and go out once enough BRICS items are there or age out after 36 hours. So a small hourly update can show world items when earlier digests left room. Without BRICS items in the last 24 hours, no world item reaches the digest. Feeds without a region, HN and X are not counted. Pings are not affected. With `digest.each_item_once` off, a daily digest counts only the earlier dailies, since it repeats the hourly updates. The quota counts the items given to Claude; an item it leaves out can shift the split a little.

## X

**Priorities.** Every post from the accounts in `x.accounts` and `xsearch.always_digest` goes into the digest whatever it scores (at most 30 per digest; `digest.always_min_score` sets a minimum score), and it's pinged when it scores 9 or higher.

**Mentions** of you are scored as direct messages. They are pinged only when they score 9 or higher, aren't duplicates, and come from someone you follow: an account in `x.accounts` or `xsearch.accounts`, or an author seen in your home timeline or those feeds in the last 30 days. Anyone can write a mention, so mentions from anyone else reach the digest at most.

**Costs (official API).** X bills per post read.
- Reads are capped per request and per UTC day (`x.max_posts_per_poll`, `x.max_posts_per_day`). Set a spend cap in the X Developer Console as a hard limit.
- **Quotes, replies, reposts:** a quote or a reply ("Yup.") comes with the post it quotes or replies to, so the summary has context, and a repost comes with the original's full text. The API returns these referenced posts together, and each one is billed and counted by `x.max_posts_per_day`. To keep that cap, a request asks for at most a third of what is left of the day's budget. With `xsearch`, the quoted post comes inside the post and only the post itself is counted. There Claude also sees the full addresses of the links in a post (up to 3), which newsagent never opens.
- **X Articles** (`xsearch` only): a post or repost that is only a link to an article gets the article's title and the start of its text from SocialData, once per article, up to `xsearch.max_articles_per_day`. If the search result lacks the link's address, newsagent asks `t.co` where it leads, without opening the target. This happens after the searches and takes at most 30 seconds; an article that can't be read by then is not tried again, and its post keeps only the link.
- X also bills each user object it returns, so authors' usernames are looked up once and cached for 30 days. These lookups ($0.010 per new author) are not counted by `x.max_posts_per_day`. They are high only while the cache fills (at most three per post read: its author and the authors of the posts it quotes and replies to, so up to ~$6 on a 200-post day) and small after that.
- The order is accounts, then mentions, then home timeline, so the daily budget goes to the feeds with guaranteed delivery first.
- Each feed only reads posts newer than its last read. If more posts arrive than the cap allows, the excess is skipped.

## Feedback

Optional, off by default. Tap the 👍 or 👎 button under a ping, react to it with 👍 or 👎, or reply to it with `/good` or `/bad`.

- The scoring prompt then gets the titles of the last 20 items you liked and the last 20 you disliked, as a hint to your taste.
- Votes also count on digest messages that show at most 3 items (for every item in them); these get the buttons too. Votes on larger digest messages are ignored, since they are likely about the whole digest. Alarms get no buttons.
- Digest lines are numbered straight through the whole digest: if a long digest (most daily ones) is split into several messages, the first shows `1.`–`12.`, the next goes on with `13.`, and so on. Reply to any message of a digest with `/good 3 7` (or `/good 3, 7`) or `/bad 5` to vote on those lines of that digest only, whatever its size and whichever of its messages they are in; a line with several links votes for all of them. Sent without replying, `/good 3 7` votes on the latest digest (daily or hourly, not a ping) sent in the 24 hours before your message, also when it was split. A counted numbered vote gets a 👌 reaction within about a minute. Digests sent by older versions (each message numbered from 1) keep working as before: a reply picks lines of the message replied to, and a vote without a reply on such a split digest is ignored.
- Each vote is kept for a year together with a copy of the item (source, link, author, text, dates, score, flags, shown as a near miss or not), so it stays useful after the item itself is deleted. The copy shows the item as it was at the first vote, not when it was scored: the text of HN and X items is updated with newer numbers in between.
- **Near misses:** with `digest.near_misses` set, each daily digest ends with a few random items that scored 1-2 points too low, under "Just missed (please vote)". Votes on their numbers (`/good 14`) show what scoring misses; a vote on the whole message does not count for them. Each is shown once. They don't count for the BRICS quota or as already sent stories, cost no Claude call, and never cause a digest by themselves. `newsagent eval` reports votes on them separately.
- Votes are read every minute (`newsagent feedback`), so a tap gets its ✓ within about a minute. Until then Telegram shows a progress indicator on the button, until it gives up waiting.
- Needs `telegram.feedback: true` and a bot token that **only newsagent uses** (see [Feedback](feedback.md)).

## Alarms

A ⚠️ Telegram message when something stops newsagent:
- the Claude plan's usage limit (with the reset time);
- X credits or the SocialData balance used up (402);
- X or SocialData access denied (401 or 403; for X, a 403 only counts on your own endpoints);
- a daily read cap reached (`x.max_posts_per_day` or `xsearch.max_posts_per_day`);
- no poll succeeded for `alarms.poll_after` (default `1h`) or no daily digest succeeded for `alarms.digest_after` (default `26h`); hourly updates keep their own timestamp and don't hide a broken daily digest;
- Claude calls failing for `alarms.poll_after` for other reasons than the usage limit;
- a source's fetch failed `alarms.source_failures` times in a row (default `3`). The parts of X are counted one by one too, so one that keeps failing next to working ones is noticed: `x/accounts`, `x/mentions`, `x/home`, and `xsearch/search 1`, `search 2`, … (one search covers up to about 30 accounts).

While a problem lasts the alarm is repeated every 6 hours (the daily cap once per day). It ends when things work again. Set an alarm's duration or count to `0` to turn it off.

**Gone quiet.** A feed or X account can stop bringing anything without an error (renamed, moved, suspended). Once a day a poll compares each one with its own last 30 days and sends one message naming those with nothing new for longer than `alarms.quiet_after` (default `72h`) and three times their longest gap. Each is named once, until it brings something again. Sources with little history (new items in fewer than 10 polls, or over less than 14 days) are left out, and time in which the fetches failed for more than a day does not count. An X account counts as active with every post or repost, also of a story that is already stored. Accounts that post rarely or in bursts are mostly not noticed; otherwise there would be many false warnings.

**Claude not available.** A poll that fetched and stored its items but could not score them because Claude is busy or at its usage limit still counts as successful (exit code, heartbeat, `last successful poll`), since the items wait for the next poll. `newsagent status` shows the error, and Claude's own alarms above report it.

**Run status.** Each poll, daily digest, hourly digest and feedback run records its last success, last error and source failures in the database. `newsagent status` shows those, the pending scoring/ping/digest backlog, and today's X and SocialData read counts. If `alarms.heartbeat_url` is set, newsagent sends a GET request there after every successful poll or digest, for an external host-down monitor. The URL is fetched through the same network checks as feeds (public addresses only). `newsagent watchdog` runs every 15 minutes to check the stale-run alarms, so a stopped poll or daily digest timer is detected even when no poll or digest runs; it sends no heartbeat.

**Failed systemd units.** Every `newsagent-*.service` runs `OnFailure=newsagent-alert@%n.service`, which sends a 🔴 Telegram message with the host, unit, result and time (at most once per unit every 6 hours). The alert script reads the bot token and chat id straight from the config files, so it still works when a broken config stops every newsagent command.

## Safety

**Links and text**
- Links in messages always come from the fetched data, never from model output. Feed text is treated as untrusted data.
- URLs and domain names inside titles, summaries and digest text are shown defanged (`https[:]//evil[.]com`), so Telegram doesn't make them clickable; only the source link next to each item is. `@name`, `#tag`, `$TAG` and `/command` get an invisible space after the sign, for the same reason.
- Links longer than 2,048 bytes (HTML-escaped) are not used, with a warning in the log: a discussion link that long is dropped, and an item link that long is replaced by the discussion link; if there is none, the item is skipped. Cutting such a link would break it, and keeping it could break the HTML when a message is split into parts.

**Network**
- newsagent refuses to connect to loopback, private, CGNAT (Tailscale), NAT64, reserved (240.0.0.0/4), link-local or multicast addresses, so a compromised feed can't point it at internal services.
- Exceptions: feeds whose URL is an IP address, and feeds marked `"private": true` (their DNS is then trusted). The exception covers only that feed's own requests: another feed can't redirect to its host.
- The check runs on the address actually connected to, so DNS rebinding can't get around it.
- Redirects from https to http are refused. Plain `http://` feeds work but log a warning at every run.

**Claude CLI.** It runs with every tool, MCP server and settings file disabled, and with a clean environment (so no `ANTHROPIC_API_KEY` can switch it to API billing).

**Secrets and services.** Secrets come from the environment only, never from the config file. On the host they are in a root-only file, and so is the config; systemd hands each service a private copy of it (`LoadCredential=`). The systemd units run newsagent as an unprivileged dynamic user in a sandbox; only the failure alert runs as root, since it reads those files.

## Reliability

- **Config:** `newsagent-apply-config` validates a candidate with `newsagent check` and the live secrets before atomically replacing `/etc/newsagent/config.json` (keeping a timestamped backup), so an invalid edit does not stop the services.
- **Database:** `newsagent` runs `PRAGMA quick_check` before each poll and a full `PRAGMA integrity_check` before migrations and backups, and saves a `newsagent.db.pre-migrate-<timestamp>-<random>` snapshot (mode 0600) before applying schema migrations. Concurrent opens serialize schema setup and migration with a lock file next to the database. `newsagent backup` writes a consistent online copy with `VACUUM INTO`, mode 0600; see [Backup and restore](operations.md#backup-and-restore).
- **Usage limit:** items stay unscored and are retried on later polls for up to 48 hours.
- **Other temporary failures** (CLI crash, overload, timeout) count against 24 tries (about 6 hours). Other errors count against 3 tries.
- **One bad item:** items whose batch failed are scored after all newer ones, and in smaller batches after each failure, down to one item. So only an item that fails by itself is given up.
- **Digest:** after a temporary failure (not the usage limit) the call to Claude is repeated once, 30 seconds later, if enough of the run's time is left. Otherwise the items wait for the next digest.
- **Sending:** an item is marked as sent only after Telegram accepts it, so failed sends are retried on the next run.
- **Rejected messages:** a message Telegram rejects for its content (bad HTML, too long) is resent once as plain text. If that fails too, it is logged and skipped, so it cannot block the messages behind it. Digest items in a skipped part stay pending for the next digest, unless a sent part showed the same item too (another item with the same link does not count).
