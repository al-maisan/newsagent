# Feedback

With feedback on, you vote 👍 or 👎 on what newsagent sends, and Claude uses your votes as a hint when it scores new items. It is off by default. How to vote, and which votes count: [How it works](how-it-works.md#feedback). This page is about turning it on, and the details.

## Use a bot of its own

**Only turn feedback on for a bot token that newsagent alone uses.** newsagent reads the votes with the Bot API's `getUpdates`, and only one program can read a bot's updates:

- If another program (e.g. another bot framework) reads them with the same token, each takes updates away from the other, and Telegram answers `409 Conflict`.
- With a webhook set, `getUpdates` doesn't work at all.

With feedback off, newsagent never calls `getUpdates`.

## Turn it on

1. `telegram.chat_id` must be your private chat with the bot (a positive number).
2. Set `"feedback": true` in the `"telegram"` block and [apply the config](configuration.md#changing-the-config).
3. Turn on the timer that reads the votes every minute, and run it once:

   ```sh
   sudo systemctl enable --now newsagent-feedback.timer && sudo systemctl start newsagent-feedback.service; sudo journalctl -u newsagent-feedback -n 20 --no-pager
   ```

To turn it off, set `"feedback": false` and stop the timer:

```sh
sudo systemctl disable --now newsagent-feedback.timer
```

## Rules for votes

- A later vote on the same item replaces the earlier one. Taking a reaction back withdraws the vote.
- Your interests (`llm.interests`) still come first; votes only refine the scores.
- `/good 3 7`: only whole numbers, separated by spaces or commas, at most 20 different ones. `/good@yourbot 3` works too. If anything else in the message contains a digit (`/good 3;7`, `/good 3 and 7`), the whole vote is ignored. Words without digits (`/good thanks`) make it a vote on the whole message.
- Line numbers the digest doesn't have are skipped, and so are those of a digest message Telegram rejected.
- `/good 3` without replying counts for the latest digest sent before your message, so an hourly update that goes out later doesn't take your vote. `/good` without a number and without replying is ignored.
- Votes on alarms and on messages older than 30 days are ignored.
- Telegram keeps unread updates for 24 hours. If newsagent doesn't read votes for longer, they are lost.

Right after an upgrade from a version without line numbers, numbered votes don't work on its messages. Numbered votes without a reply are ignored until the next digest.

## Confirmation

- **Buttons:** newsagent answers the tap ("Saved 👍", "Saved 👎" or "Not counted") and marks the button with a ✓. Telegram may stop waiting before the answer comes; the ✓ is what counts. A later tap moves the ✓; a reaction or reply doesn't.
- **Numbered votes** get a 👌 reaction.
- A vote is stored before it is confirmed, so a failed confirmation never loses a vote. Each confirmation gets at most 5 seconds and is skipped when less than 20 of the run's 45 seconds are left.
- If reading votes fails, the run fails and logs `feedback:`. If Telegram is only briefly unavailable (timeout, network error, rate limit, server error), the run logs a warning and counts as a success, unless no check has worked for 15 minutes. Votes not stored yet are read again a minute later. Reading a vote twice gives the same result.

## If votes have no effect

Look for the `feedback read` line in `sudo journalctl -u newsagent-feedback`. It counts the votes, and why others were ignored:

| Counter | Meaning |
|---|---|
| `votes` | votes that counted |
| `votes_on_large_digest_parts` | votes on a whole digest message with more than 3 items |
| `votes_on_unknown_messages` | votes on alarms, or on messages newsagent has no record of |
| `line_votes_without_valid_line` | none of the numbers is in the digest |
| `line_numbers_out_of_range` | single numbers that are not in the digest |
| `line_votes_without_digest` | no digest in the 24 hours before the vote |
| `line_votes_on_split_digests` | votes without a reply on a split digest of an older version, whose messages each start at 1 |
| `invalid_line_votes` | something else than whole numbers, or more than 20 |
| `button_clicks` | button taps read |
| `clicks_answered_too_late` | taps answered after Telegram stopped waiting; the votes count |
| `click_calls_skipped` | confirmations skipped for lack of time; the votes count |

If only reactions have no effect, reply with `/good` or `/bad` instead. The Bot API docs say a bot must be an administrator of the chat to get reactions, which private chats don't have. Replies always reach the bot.

## Privacy

Only messages, reactions and button taps from you, in your private chat with the bot, count. newsagent asks Telegram only for these kinds of updates (`allowed_updates`), and Telegram keeps that setting for the bot. Message text is only checked for the two commands and line numbers, never stored or passed on. A button only says 👍 or 👎; which items it is about comes from newsagent's own record.

## Switching to another bot

Message ids count per bot. The new bot's messages can get ids that newsagent recorded for the old one (kept for 30 days), and votes on them would count for the old items. So turn feedback off first, or clear the recorded messages (your votes stay). This stops the units and clears them (needs the `sqlite3` CLI):

```sh
sudo systemctl stop newsagent-poll.timer newsagent-digest.timer newsagent-hourly.timer newsagent-feedback.timer newsagent-poll.service newsagent-digest.service newsagent-hourly.service newsagent-feedback.service && sudo sqlite3 /var/lib/newsagent/newsagent.db 'DELETE FROM sent_lines; DELETE FROM sent_messages;'
```

Then change `TELEGRAM_BOT_TOKEN` and start the timers you use again, e.g.:

```sh
sudo systemctl start newsagent-poll.timer newsagent-digest.timer newsagent-feedback.timer
```
