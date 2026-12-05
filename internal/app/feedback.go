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
// 👍 or 👎 reaction, or a reply "/good" or "/bad". A vote on a digest message
// counts for every item in it, but only if it shows at most maxVoteItems.
//
// Only one program may read a bot's updates (getUpdates), so Feedback must
// only be set for a bot token that no other program uses.
type Feedback struct {
	// ChatID is the reader's private chat (telegram.chat_id); updates from
	// anywhere else are ignored.
	ChatID int64
	// SendID sends a message and returns its id; it replaces App.Send for
	// pings and digests, so votes on them can be attributed.
	SendID func(ctx context.Context, html string) (int64, error)
	// Updates fetches pending updates (see telegram.Client.Updates).
	Updates func(ctx context.Context, offset int64) ([]telegram.Update, error)
}

// maxFeedbackPages and feedbackTimeout cap the getUpdates calls per poll,
// so reading votes never holds up scoring for long. Updates of a page that
// was not confirmed come back in the next poll and are applied again, which
// gives the same result.
const (
	maxFeedbackPages = 10
	feedbackTimeout  = time.Minute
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
// so a stored offset could skip new ones.
func (a *App) readFeedback(ctx context.Context) error {
	f := a.Feedback
	if f == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, feedbackTimeout)
	defer cancel()
	var offset int64
	applied, tooMany, unknown := 0, 0, 0
	for range maxFeedbackPages {
		ups, err := f.Updates(ctx, offset)
		if err != nil {
			return fmt.Errorf("feedback: %w", err)
		}
		if len(ups) == 0 {
			break
		}
		var votes []store.Vote
		for _, u := range ups {
			offset = max(offset, u.UpdateID+1)
			if v, ok := f.vote(u); ok {
				votes = append(votes, v)
			}
		}
		n, big, err := a.Store.ApplyVotes(ctx, votes, maxVoteItems)
		if err != nil {
			return fmt.Errorf("feedback: store votes: %w", err)
		}
		applied += n
		tooMany += big
		unknown += len(votes) - n - big
	}
	if applied+tooMany+unknown > 0 {
		slog.Info("feedback read", "votes", applied, "votes_on_large_digest_parts", tooMany,
			"votes_on_unknown_messages", unknown, "max_items", maxVoteItems)
	}
	return nil
}

// vote returns the reader's vote in u, if any. Only the reader's own
// messages and reactions in their private chat count; message text is
// untrusted and only matched against the two commands.
func (f *Feedback) vote(u telegram.Update) (store.Vote, bool) {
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

// sendItems sends a message that shows items. With Feedback set, it also
// records the message's id, so a vote on it can be attributed; a failure to
// record is only logged, since the message went out.
func (a *App) sendItems(ctx context.Context, html string, ids []int64) error {
	if a.Feedback == nil {
		return a.Send(ctx, html)
	}
	mid, err := a.Feedback.SendID(ctx, html)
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
