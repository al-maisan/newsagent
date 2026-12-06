package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/al-maisan/newsagent/internal/store"
	"github.com/al-maisan/newsagent/internal/telegram"
)

// Feedback reads the reader's votes on pings and small digest messages: a
// click on the message's 👍 or 👎 button, a 👍 or 👎 reaction, or a reply
// "/good" or "/bad". A vote on a digest message counts for every item in it,
// but only if it shows at most maxVoteItems; only such messages get buttons.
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

// maxFeedbackPages and feedbackTimeout cap the getUpdates calls per poll,
// so reading votes never holds up scoring for long. Updates of a page that
// was not confirmed come back in the next poll and are applied again, which
// gives the same result.
const (
	maxFeedbackPages = 10
	feedbackTimeout  = time.Minute
)

// clickTimeout caps each answer to a button click and each button edit.
// They are cosmetic (the votes are stored by then), so they stop once less
// than clickTimeout+clickReserve of the feedback time is left: the reserve
// is for reading, and so confirming, the next page of updates.
const (
	clickTimeout = 5 * time.Second
	clickReserve = 15 * time.Second
)

// maxVoteItems is the most items a message may show for a vote on it to
// count. A vote on a long digest part is likely about the digest as a
// whole; counted for each item, one digest's titles (often anyone's X
// posts) would fill the liked or disliked list.
const maxVoteItems = 3

// readFeedback applies the reader's new votes. Each page of updates is
// confirmed to Telegram (by asking for the next one) only after its votes
// are stored, so a failure never loses a vote. Telegram's own confirmation
// is the read position: update ids may jump after a week without updates,
// so a stored offset could skip new ones. Button clicks are answered only
// after their page's votes are stored.
func (a *App) readFeedback(ctx context.Context) error {
	f := a.Feedback
	if f == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, feedbackTimeout)
	defer cancel()
	var offset int64
	var counts [3]int // by store.VoteResult
	clicks := clickStats{}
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
			v, ok := f.vote(u, a.Now())
			if q := u.CallbackQuery; q != nil {
				c := click{queryID: q.ID, vote: -1}
				if ok {
					c.vote = len(votes)
				}
				page = append(page, c)
			}
			if ok {
				votes = append(votes, v)
			}
		}
		res, err := a.Store.ApplyVotes(ctx, votes, maxVoteItems)
		if err != nil {
			return fmt.Errorf("feedback: store votes: %w", err)
		}
		for _, r := range res {
			counts[r]++
		}
		a.answerClicks(ctx, page, votes, res, &clicks)
	}
	if counts[store.VoteApplied]+counts[store.VoteTooMany]+counts[store.VoteUnknown]+clicks.n > 0 {
		slog.Info("feedback read", "votes", counts[store.VoteApplied], "votes_on_large_digest_parts", counts[store.VoteTooMany],
			"votes_on_unknown_messages", counts[store.VoteUnknown], "max_items", maxVoteItems,
			"button_clicks", clicks.n, "clicks_answered_too_late", clicks.late, "click_calls_skipped", clicks.skipped)
	}
	return nil
}

// click is a button click of a page of updates; vote is the index of its
// vote in the page's votes, or -1 if it carries none.
type click struct {
	queryID string
	vote    int
}

// clickStats counts button clicks, those whose answer came after Telegram's
// time to answer, and the answers and button edits skipped for lack of time.
type clickStats struct{ n, late, skipped int }

// answerClicks answers each click of a page whose votes are stored (res),
// telling whether its vote counted, and marks the chosen button on each
// message with a counted click (the last one counts). Failures and skipped
// calls are only logged: the votes are stored, and a click Telegram sends
// again is applied again with the same result.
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

// vote returns the reader's vote in u, if any. Only the reader's own
// messages, reactions and button clicks in their private chat count; message
// text and button data are untrusted and only matched against the known
// commands and data. A click has no time of its own: it counts as now.
func (f *Feedback) vote(u telegram.Update, now time.Time) (store.Vote, bool) {
	if q := u.CallbackQuery; q != nil {
		m := q.Message
		if m == nil || m.Chat.Type != "private" || m.Chat.ID != f.ChatID || q.From == nil || q.From.ID != f.ChatID || q.From.IsBot {
			return store.Vote{}, false
		}
		val := map[string]int{dataLike: 1, dataDislike: -1}[q.Data]
		if val == 0 {
			return store.Vote{}, false
		}
		return store.Vote{MessageID: m.MessageID, Value: val, At: now}, true
	}
	if m := u.Message; m != nil {
		if m.Chat.Type != "private" || m.Chat.ID != f.ChatID || m.From == nil || m.From.ID != f.ChatID || m.From.IsBot || m.ReplyTo == nil {
			return store.Vote{}, false
		}
		cmd, _, _ := strings.Cut(strings.TrimSpace(m.Text), " ")
		cmd, _, _ = strings.Cut(cmd, "@") // "/good@newsbot"
		val := map[string]int{"/good": 1, "/bad": -1}[strings.ToLower(cmd)]
		if val == 0 {
			return store.Vote{}, false
		}
		return store.Vote{MessageID: m.ReplyTo.MessageID, Value: val, At: time.Unix(m.Date, 0)}, true
	}
	if r := u.MessageReaction; r != nil {
		if r.Chat.Type != "private" || r.Chat.ID != f.ChatID || r.User == nil || r.User.ID != f.ChatID || r.User.IsBot {
			return store.Vote{}, false
		}
		val := thumbs(r.NewReaction)
		if val == 0 && thumbs(r.OldReaction) == 0 {
			return store.Vote{}, false // neither old nor new reaction is a vote
		}
		return store.Vote{MessageID: r.MessageID, Value: val, At: time.Unix(r.Date, 0)}, true
	}
	return store.Vote{}, false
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

// sendItems sends a message that shows items. With Feedback set, it adds
// the vote buttons if the message shows at most maxVoteItems items, and
// records the message's id, so a vote on it can be attributed; a failure to
// record is only logged, since the message went out.
func (a *App) sendItems(ctx context.Context, html string, ids []int64) error {
	if a.Feedback == nil {
		return a.Send(ctx, html)
	}
	var kb *telegram.InlineKeyboard
	if n := len(distinct(ids)); n > 0 && n <= maxVoteItems {
		kb = voteKeyboard(0)
	}
	mid, err := a.Feedback.SendID(ctx, html, kb)
	if err != nil {
		return err
	}
	if mid != 0 && len(ids) > 0 {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markTimeout)
		defer cancel()
		if err := a.Store.RecordMessage(rctx, mid, ids, a.Now()); err != nil {
			slog.Warn("feedback: record message", "message_id", mid, "err", err)
		}
	}
	return nil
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
