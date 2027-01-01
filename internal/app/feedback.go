package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/al-maisan/newsagent/internal/store"
	"github.com/al-maisan/newsagent/internal/telegram"
)

// Feedback reads the reader's votes on pings and small digest messages: a
// click on the message's 👍 or 👎 button, a 👍 or 👎 reaction, or a reply
// "/good" or "/bad". A vote on a digest message counts for every item in it,
// but only if it shows at most maxVoteItems; only such messages get buttons.
// Digest lines are numbered straight through all messages of a digest, and
// a reply "/good 3 7" or "/bad 5" to any of them votes on those lines of the
// digest, whatever its size. Sent without replying, it votes on the lines
// of the latest digest sent before it (if that was sent by an older version,
// which numbered each message from 1: only if it went out in one message).
//
// Only one program may read a bot's updates (getUpdates), so Feedback must
// only be set for a bot token that no other program uses.
type Feedback struct {
	// ChatID is the reader's private chat (telegram.chat_id); updates from
	// anywhere else are ignored.
	ChatID int64
	// SendID sends a message, with the buttons kb if not nil, and returns
	// its id; it replaces App.Send for pings and digests, so votes on them
	// can be attributed.
	SendID func(ctx context.Context, html string, kb *telegram.InlineKeyboard) (int64, error)
	// Updates fetches pending updates (see telegram.Client.Updates).
	Updates func(ctx context.Context, offset int64) ([]telegram.Update, error)
	// Answer answers a button click (see telegram.Client.AnswerCallback).
	Answer func(ctx context.Context, queryID, text string) error
	// EditKeyboard replaces a message's buttons (see
	// telegram.Client.EditKeyboard).
	EditKeyboard func(ctx context.Context, messageID int64, kb *telegram.InlineKeyboard) error
	// React sets a reaction on a message (see telegram.Client.React); it
	// confirms counted numbered votes. Optional.
	React func(ctx context.Context, messageID int64, emoji string) error
}

// Button data: the vote only. The message, and so the items, come from the
// click's message id and the recorded sent messages, never from the data.
const (
	dataLike    = "v:+1"
	dataDislike = "v:-1"
)

// voteKeyboard returns the 👍 / 👎 buttons, with the chosen vote (1 or -1)
// marked.
func voteKeyboard(chosen int) *telegram.InlineKeyboard {
	up, down := "👍", "👎"
	switch chosen {
	case 1:
		up += " ✓"
	case -1:
		down += " ✓"
	}
	return &telegram.InlineKeyboard{Rows: [][]telegram.Button{{{Text: up, Data: dataLike}, {Text: down, Data: dataDislike}}}}
}

// maxFeedbackPages caps the getUpdates calls per run; the caller's
// deadline caps its time. Updates of a page that was not confirmed come back
// in the next run and are applied again, which gives the same result.
const maxFeedbackPages = 10

// clickTimeout caps each answer to a button click, each button edit and
// each reaction confirming a numbered reply.
// They are cosmetic (the votes are stored by then), so they stop once less
// than clickTimeout+clickReserve is left before the run's deadline: the
// reserve is for reading, and so confirming, the next page of updates.
const (
	clickTimeout = 5 * time.Second
	clickReserve = 15 * time.Second
)

// maxVoteItems is the most items a message may show for a vote on it to
// count. A vote on a long digest part is likely about the digest as a
// whole; counted for each item, one digest's titles (often anyone's X
// posts) would fill the liked or disliked list.
const maxVoteItems = 3

// maxVoteLines is the most line numbers one reply may vote on.
const maxVoteLines = 20

// countedReaction is set on a numbered vote that counted.
const countedReaction = "👌"

// feedbackGrace is how long vote checks may fail on temporary Telegram errors
// before a run fails (and its systemd unit sends an alert).
const feedbackGrace = 15 * time.Minute

// ReadFeedback applies the reader's new votes (nil Feedback: nothing to do).
// The feedback command runs it every minute; nothing else may read the
// bot's updates. Each page of updates is confirmed to Telegram (by asking
// for the next one) only after its votes are stored, so a failure never
// loses a vote. Telegram's own confirmation is the read position: update
// ids may jump after a week without updates, so a stored offset could skip
// new ones. Button clicks are answered only after their page's votes are
// stored. A temporary Telegram error is recorded, but only logged as a warning
// while the last successful check is less than feedbackGrace old: the next run
// reads the votes.
func (a *App) ReadFeedback(ctx context.Context) (err error) {
	f := a.Feedback
	if f == nil {
		return nil
	}
	defer func() {
		a.finishRun(ctx, "feedback", err)
		if telegram.IsTemporary(err) && a.feedbackWorked(ctx) {
			slog.Warn("votes not read, the next run tries again", "err", err)
			err = nil
		}
	}()
	var offset int64
	counts := map[store.VoteResult]int{}
	clicks := clickStats{}
	ignored, invalid := 0, 0 // line numbers out of range, malformed numbered replies
	for range maxFeedbackPages {
		ups, err := f.Updates(ctx, offset)
		if err != nil {
			return fmt.Errorf("feedback: %w", err)
		}
		if len(ups) == 0 {
			break
		}
		var votes []store.Vote
		var page []click
		for _, u := range ups {
			offset = max(offset, u.UpdateID+1)
			v, ok, err := f.vote(u, a.Now())
			if err != nil {
				invalid++
			}
			c := click{vote: -1}
			if ok {
				c.vote = len(votes)
				votes = append(votes, v)
			}
			if q := u.CallbackQuery; q != nil {
				c.queryID = q.ID
				page = append(page, c)
			} else if ok && len(v.Lines) > 0 {
				c.replyID = u.Message.MessageID
				page = append(page, c)
			}
		}
		res, n, err := a.Store.ApplyVotes(ctx, votes, maxVoteItems)
		if err != nil {
			return fmt.Errorf("feedback: store votes: %w", err)
		}
		ignored += n
		for _, r := range res {
			counts[r]++
		}
		a.answerClicks(ctx, page, votes, res, &clicks)
	}
	if len(counts)+clicks.n+invalid > 0 {
		slog.Info("feedback read", "votes", counts[store.VoteApplied], "votes_on_large_digest_parts", counts[store.VoteTooMany],
			"votes_on_unknown_messages", counts[store.VoteUnknown], "max_items", maxVoteItems,
			"line_votes_without_valid_line", counts[store.VoteNoLine], "line_numbers_out_of_range", ignored,
			"line_votes_without_digest", counts[store.VoteNoDigest], "line_votes_on_split_digests", counts[store.VoteSplitDigest],
			"invalid_line_votes", invalid, "button_clicks", clicks.n, "clicks_answered_too_late", clicks.late,
			"click_calls_skipped", clicks.skipped)
	}
	return nil
}

// feedbackWorked reports whether a vote check succeeded in the last
// feedbackGrace.
func (a *App) feedbackWorked(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusTimeout)
	defer cancel()
	v, err := a.Store.Get(ctx, kvLastFeedback)
	if err != nil {
		slog.Warn("feedback: read last success", "err", err)
		return false
	}
	age := a.Now().Sub(time.Unix(parseUnix(v), 0))
	return age >= 0 && age < feedbackGrace
}

// click is a button click (queryID set) or a numbered reply (replyID set)
// of a page of updates; vote is the index of its vote in the page's votes,
// or -1 if it carries none.
type click struct {
	queryID string
	replyID int64
	vote    int
}

// clickStats counts button clicks, those whose answer came after Telegram's
// time to answer, and the answers and button edits skipped for lack of time.
type clickStats struct{ n, late, skipped int }

// answerClicks answers each click of a page whose votes are stored (res),
// telling whether its vote counted, confirms each counted numbered reply
// with a reaction, and marks the chosen button on each message with a
// counted click (the last one counts). Failures and skipped calls are only
// logged: the votes are stored, and a click or reply Telegram sends again is
// applied again with the same result.
func (a *App) answerClicks(ctx context.Context, page []click, votes []store.Vote, res []store.VoteResult, st *clickStats) {
	f := a.Feedback
	// call runs fn with its own timeout, or skips it (nil error) if too
	// little time is left.
	call := func(fn func(context.Context) error) error {
		if left, ok := a.timeLeft(ctx); ok && left < clickTimeout+clickReserve {
			st.skipped++
			return nil
		}
		cctx, cancel := context.WithTimeout(ctx, clickTimeout)
		defer cancel()
		return fn(cctx)
	}
	chosen := map[int64]int{} // message id -> vote of its last counted click
	var msgs []int64
	for _, c := range page {
		if c.queryID == "" {
			if f.React == nil || res[c.vote] != store.VoteApplied {
				continue
			}
			if err := call(func(ctx context.Context) error { return f.React(ctx, c.replyID, countedReaction) }); err != nil {
				slog.Warn("feedback: confirm reply", "message_id", c.replyID, "err", err)
			}
			continue
		}
		st.n++
		text := "Not counted"
		if c.vote >= 0 && res[c.vote] == store.VoteApplied {
			v := votes[c.vote]
			text = map[int]string{1: "Saved 👍", -1: "Saved 👎"}[v.Value]
			if _, ok := chosen[v.MessageID]; !ok {
				msgs = append(msgs, v.MessageID)
			}
			chosen[v.MessageID] = v.Value
		}
		switch err := call(func(ctx context.Context) error { return f.Answer(ctx, c.queryID, text) }); {
		case telegram.IsQueryTooOld(err):
			st.late++
		case err != nil:
			slog.Warn("feedback: answer button click", "err", err)
		}
	}
	for _, mid := range msgs {
		if err := call(func(ctx context.Context) error { return f.EditKeyboard(ctx, mid, voteKeyboard(chosen[mid])) }); err != nil {
			slog.Warn("feedback: mark chosen button", "message_id", mid, "err", err)
		}
	}
}

// vote returns the reader's vote in u, if any, and an error for a reader's
// numbered reply or vote that is malformed (ignored). A numbered vote that
// is not a reply is on the latest digest sent before the message's date;
// any other vote must be a reply. Only the reader's own messages, reactions
// and button clicks in their private chat count; message text and button
// data are untrusted and only matched against the known commands and data. A click has no time of its own: it counts as now.
func (f *Feedback) vote(u telegram.Update, now time.Time) (store.Vote, bool, error) {
	if q := u.CallbackQuery; q != nil {
		m := q.Message
		if m == nil || m.Chat.Type != "private" || m.Chat.ID != f.ChatID || q.From == nil || q.From.ID != f.ChatID || q.From.IsBot {
			return store.Vote{}, false, nil
		}
		val := map[string]int{dataLike: 1, dataDislike: -1}[q.Data]
		if val == 0 {
			return store.Vote{}, false, nil
		}
		return store.Vote{MessageID: m.MessageID, Value: val, At: now}, true, nil
	}
	if m := u.Message; m != nil {
		if m.Chat.Type != "private" || m.Chat.ID != f.ChatID || m.From == nil || m.From.ID != f.ChatID || m.From.IsBot {
			return store.Vote{}, false, nil
		}
		val, lines, err := command(m.Text)
		if val == 0 || err != nil {
			return store.Vote{}, false, err
		}
		v := store.Vote{Value: val, At: time.Unix(m.Date, 0), Lines: lines}
		if m.ReplyTo != nil {
			v.MessageID = m.ReplyTo.MessageID
		} else if v.Latest = len(lines) > 0; !v.Latest {
			return store.Vote{}, false, nil
		}
		return v, true, nil
	}
	if r := u.MessageReaction; r != nil {
		if r.Chat.Type != "private" || r.Chat.ID != f.ChatID || r.User == nil || r.User.ID != f.ChatID || r.User.IsBot {
			return store.Vote{}, false, nil
		}
		val := thumbs(r.NewReaction)
		if val == 0 && thumbs(r.OldReaction) == 0 {
			return store.Vote{}, false, nil // neither old nor new reaction is a vote
		}
		return store.Vote{MessageID: r.MessageID, Value: val, At: time.Unix(r.Date, 0)}, true, nil
	}
	return store.Vote{}, false, nil
}

// command parses a reply: "/good" or "/bad" (also "/good@newsbot"), 1 or -1,
// and 0 for anything else. Words after a bare command are ignored, but if
// any of them has a digit the reply votes on lines: then every word
// (separated by spaces and/or commas) must be a whole number (a line
// number), and at most maxVoteLines distinct ones are allowed; lines holds
// them in order, without repeats.
func command(text string) (val int, lines []int, err error) {
	cmd, rest, _ := strings.Cut(strings.TrimSpace(text), " ")
	cmd, _, _ = strings.Cut(cmd, "@")
	val = map[string]int{"/good": 1, "/bad": -1}[strings.ToLower(cmd)]
	args := strings.FieldsFunc(rest, func(r rune) bool { return unicode.IsSpace(r) || r == ',' })
	if val == 0 || !slices.ContainsFunc(args, func(a string) bool { return strings.IndexFunc(a, unicode.IsDigit) >= 0 }) {
		return val, nil, nil
	}
	for _, a := range args {
		if strings.IndexFunc(a, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
			return 0, nil, errors.New("line number is not a whole number")
		}
		n, err := strconv.Atoi(a)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return 0, nil, err
		}
		// Too large a number is clipped to the largest int: out of range.
		if !slices.Contains(lines, n) {
			lines = append(lines, n)
		}
		if len(lines) > maxVoteLines {
			return 0, nil, fmt.Errorf("more than %d line numbers", maxVoteLines)
		}
	}
	return val, lines, nil
}

// thumbs returns 1 for 👍, -1 for 👎, and 0 for none or both.
func thumbs(rs []telegram.Reaction) int {
	v := 0
	for _, r := range rs {
		if r.Type != "emoji" {
			continue
		}
		switch r.Emoji {
		case "👍":
			v |= 1
		case "👎":
			v |= 2
		}
	}
	return map[int]int{1: 1, 2: -1}[v]
}

// sendItems sends a message that shows the items of m (see store.Sent; its
// MessageID is set here, and a digest's first message, m.Digest 0, gets its
// own id as digest id) and returns its id (0 if unknown or without
// Feedback). With Feedback set, it adds the vote buttons if the message
// shows at most maxVoteItems items, and records the message, so a vote on
// it can be attributed; a failure to record is only logged, since the
// message went out.
func (a *App) sendItems(ctx context.Context, html string, m store.Sent) (int64, error) {
	if a.Feedback == nil {
		return 0, a.Send(ctx, html)
	}
	var kb *telegram.InlineKeyboard
	if n := len(distinct(m.Items)); n > 0 && n <= maxVoteItems {
		kb = voteKeyboard(0)
	}
	mid, err := a.Feedback.SendID(ctx, html, kb)
	if err != nil {
		return 0, err
	}
	if mid != 0 && len(m.Items)+len(m.Lines) > 0 {
		m.MessageID = mid
		if m.Parts > 0 && m.Digest == 0 {
			m.Digest = mid
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markTimeout)
		defer cancel()
		if err := a.Store.RecordMessage(rctx, m, a.Now()); err != nil {
			slog.Warn("feedback: record message", "message_id", mid, "err", err)
		}
	}
	return mid, nil
}

// distinct returns ids without repeats, in order.
func distinct(ids []int64) []int64 {
	seen := make(map[int64]bool, len(ids))
	var out []int64
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
