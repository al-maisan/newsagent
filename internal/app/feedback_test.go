package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/al-maisan/newsagent/internal/store"
	"github.com/al-maisan/newsagent/internal/telegram"
)

const reader = 5

// fakeBot hands out message ids and serves pages of updates by offset.
type fakeBot struct {
	nextID  int64
	sent    map[int64]string // message id -> text
	pages   map[int64][]telegram.Update
	offsets []int64 // offsets Updates was called with
	err     error
}

func withFeedback(a *App) *fakeBot {
	b := &fakeBot{nextID: 100, sent: map[int64]string{}, pages: map[int64][]telegram.Update{}}
	a.Feedback = &Feedback{
		ChatID: reader,
		SendID: func(_ context.Context, s string) (int64, error) {
			b.nextID++
			b.sent[b.nextID] = s
			return b.nextID, nil
		},
		Updates: func(_ context.Context, offset int64) ([]telegram.Update, error) {
			b.offsets = append(b.offsets, offset)
			if b.err != nil {
				return nil, b.err
			}
			return b.pages[offset], nil
		},
	}
	return b
}

func private(id int64) telegram.Chat { return telegram.Chat{ID: id, Type: "private"} }

func reply(upd, to int64, from int64, text string) telegram.Update {
	m := &telegram.Message{MessageID: upd + 1000, From: &telegram.User{ID: from}, Chat: private(from), Date: now.Unix() + upd, Text: text}
	if to != 0 {
		m.ReplyTo = &struct {
			MessageID int64 `json:"message_id"`
		}{to}
	}
	return telegram.Update{UpdateID: upd, Message: m}
}

func react(upd, msg, from int64, old, new string) telegram.Update {
	rs := func(e string) []telegram.Reaction {
		if e == "" {
			return nil
		}
		return []telegram.Reaction{{Type: "emoji", Emoji: e}}
	}
	return telegram.Update{UpdateID: upd, MessageReaction: &telegram.MessageReaction{
		Chat: private(from), MessageID: msg, User: &telegram.User{ID: from}, Date: now.Unix() + upd,
		OldReaction: rs(old), NewReaction: rs(new)}}
}

func TestFeedbackFromPingAndDigest(t *testing.T) {
	m := &fakeModel{scores: map[string]int{"Huge": 10, "Mid": 7}}
	a, sent := newApp(t, m, []store.Item{item("1", "Huge"), item("2", "Mid")})
	b := withFeedback(a)
	ctx := context.Background()
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Digest(ctx, store.Daily); err != nil {
		t.Fatal(err)
	}
	// Pings and digests go through SendID only.
	if len(*sent) != 0 || len(b.sent) != 2 || !strings.Contains(b.sent[101], "Huge") || !strings.Contains(b.sent[102], "e.com/2") {
		t.Fatalf("sent %q via Send, %v via SendID", *sent, b.sent)
	}
	group := reply(5, 102, reader, "/good")
	group.Message.Chat = telegram.Chat{ID: -7, Type: "group"}
	bot := react(6, 101, reader, "", "👍")
	bot.MessageReaction.User.IsBot = true
	b.pages[0] = []telegram.Update{
		react(1, 101, reader, "", "👎"),
		react(2, 101, reader, "👎", "👍"), // changed mind: liked
		reply(3, 102, reader, " /BAD@newsbot please"),
		react(4, 102, 6, "", "👍"), // someone else
		group,
		bot,
		reply(7, 102, reader, "great"),  // not a command
		reply(8, 0, reader, "/good"),    // not a reply
		react(9, 777, reader, "", "👍"),  // unknown message
		react(10, 101, reader, "", "❤"), // not a vote
		{UpdateID: 11},                  // other update type
	}
	b.pages[12] = []telegram.Update{reply(12, 101, reader, "/good")}
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	// The first poll read once; this one reads until an empty page, which
	// confirms the last one.
	if fmt.Sprint(b.offsets) != "[0 0 12 13]" {
		t.Fatalf("offsets %v", b.offsets)
	}
	// The digest (102) showed both items, so /bad on it disliked both; the
	// later /good on the ping (101) liked Huge again.
	liked, disliked, err := a.Store.Feedback(ctx, 20)
	if err != nil || fmt.Sprint(liked) != "[Huge]" || fmt.Sprint(disliked) != "[Mid]" {
		t.Fatalf("liked=%q disliked=%q err=%v", liked, disliked, err)
	}
	// Taking the reaction back withdraws the vote.
	b.pages[0] = []telegram.Update{react(13, 101, reader, "👍", "")}
	b.pages[12] = nil
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if liked, _, _ := a.Store.Feedback(ctx, 20); len(liked) != 0 {
		t.Fatalf("withdrawn vote kept: %q", liked)
	}
}

func TestFeedbackUnconfirmedOnStoreFailure(t *testing.T) {
	a, _ := newApp(t, &fakeModel{}, nil)
	b := withFeedback(a)
	b.pages[0] = []telegram.Update{react(1, 101, reader, "", "👍")}
	a.Store.Close()
	if err := a.readFeedback(context.Background()); err == nil {
		t.Fatal("want store error")
	}
	// Not confirmed: the next poll gets the same updates again.
	if fmt.Sprint(b.offsets) != "[0]" {
		t.Fatalf("offsets %v", b.offsets)
	}
}

func TestFeedbackErrorDoesNotStopPoll(t *testing.T) {
	m := &fakeModel{scores: map[string]int{"Huge": 10}}
	a, _ := newApp(t, m, []store.Item{item("1", "Huge")})
	b := withFeedback(a)
	b.err = errors.New("telegram: http 409: Conflict")
	err := a.Poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "feedback") || len(b.sent) != 1 {
		t.Fatalf("err=%v sent=%d", err, len(b.sent))
	}
}

func TestPartIDs(t *testing.T) {
	spans := []span{{0, 5, []int64{1}}, {6, 10, []int64{2, 3}}, {11, 15, []int64{4}}}
	if got := partIDs(spans, telegram.Part{Start: 6, End: 15}); fmt.Sprint(got) != "[2 3 4]" {
		t.Fatalf("got %v", got)
	}
	if got := partIDs(spans, telegram.Part{Start: 0, End: 5}); fmt.Sprint(got) != "[1]" {
		t.Fatalf("got %v", got)
	}
}

func TestFeedbackIgnoresLargeDigestParts(t *testing.T) {
	m := &fakeModel{scores: map[string]int{"A": 7, "B": 7, "C": 7, "D": 7}}
	a, _ := newApp(t, m, []store.Item{item("1", "A"), item("2", "B"), item("3", "C"), item("4", "D")})
	b := withFeedback(a)
	ctx := context.Background()
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Digest(ctx, store.Daily); err != nil {
		t.Fatal(err)
	}
	if len(b.sent) != 1 {
		t.Fatalf("want one digest message, got %v", b.sent)
	}
	// The digest part shows 4 items, more than maxVoteItems: no votes.
	b.pages[0] = []telegram.Update{react(1, 101, reader, "", "👍"), reply(2, 101, reader, "/bad")}
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if liked, disliked, err := a.Store.Feedback(ctx, 20); err != nil || len(liked)+len(disliked) != 0 {
		t.Fatalf("liked=%q disliked=%q err=%v", liked, disliked, err)
	}
}
