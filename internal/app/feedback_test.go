package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/newsagent/internal/store"
	"github.com/al-maisan/newsagent/internal/telegram"
)

const reader = 5

// fakeBot hands out message ids and serves pages of updates by offset.
type fakeBot struct {
	nextID  int64
	sent    map[int64]string                   // message id -> text
	kbs     map[int64]*telegram.InlineKeyboard // message id -> buttons
	pages   map[int64][]telegram.Update
	offsets []int64 // offsets Updates was called with
	err     error
	answers []string // "query id: text"
	edits   []string // "message id: buttons"
	// answerErr and editErr fail Answer and EditKeyboard.
	answerErr, editErr error
}

// buttons prints a keyboard's buttons, e.g. "[👍 ✓=v:+1 👎=v:-1]".
func buttons(kb *telegram.InlineKeyboard) string {
	if kb == nil {
		return "none"
	}
	var bs []string
	for _, row := range kb.Rows {
		for _, b := range row {
			bs = append(bs, b.Text+"="+b.Data)
		}
	}
	return fmt.Sprint(bs)
}

func withFeedback(a *App) *fakeBot {
	b := &fakeBot{nextID: 100, sent: map[int64]string{}, kbs: map[int64]*telegram.InlineKeyboard{}, pages: map[int64][]telegram.Update{}}
	a.Feedback = &Feedback{
		ChatID: reader,
		SendID: func(_ context.Context, s string, kb *telegram.InlineKeyboard) (int64, error) {
			b.nextID++
			b.sent[b.nextID] = s
			b.kbs[b.nextID] = kb
			return b.nextID, nil
		},
		Answer: func(_ context.Context, id, text string) error {
			b.answers = append(b.answers, id+": "+text)
			return b.answerErr
		},
		EditKeyboard: func(_ context.Context, mid int64, kb *telegram.InlineKeyboard) error {
			b.edits = append(b.edits, fmt.Sprintf("%d: %s", mid, buttons(kb)))
			return b.editErr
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

func press(upd, msg, from int64, data string) telegram.Update {
	return telegram.Update{UpdateID: upd, CallbackQuery: &telegram.CallbackQuery{
		ID: fmt.Sprint("q", upd), From: &telegram.User{ID: from}, Data: data,
		Message: &telegram.Message{MessageID: msg, Chat: private(reader), Date: now.Unix()}}}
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
	// The digest part shows 4 items, more than maxVoteItems: no buttons, and
	// no votes.
	if b.kbs[101] != nil {
		t.Fatalf("buttons on a large digest part: %s", buttons(b.kbs[101]))
	}
	b.pages[0] = []telegram.Update{react(1, 101, reader, "", "👍"), reply(2, 101, reader, "/bad"), press(3, 101, reader, dataLike)}
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if liked, disliked, err := a.Store.Feedback(ctx, 20); err != nil || len(liked)+len(disliked) != 0 {
		t.Fatalf("liked=%q disliked=%q err=%v", liked, disliked, err)
	}
	if fmt.Sprint(b.answers) != "[q3: Not counted]" || len(b.edits) != 0 {
		t.Fatalf("answers %q edits %q", b.answers, b.edits)
	}
}

func TestFeedbackButtons(t *testing.T) {
	m := &fakeModel{scores: map[string]int{"Huge": 10, "Mid": 7}}
	a, _ := newApp(t, m, []store.Item{item("1", "Huge"), item("2", "Mid")})
	b := withFeedback(a)
	ctx := context.Background()
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Digest(ctx, store.Daily); err != nil {
		t.Fatal(err)
	}
	// The ping (101) and the 2-item digest (102) get unmarked buttons whose
	// data fits Telegram's 64 bytes.
	const plain = "[👍=v:+1 👎=v:-1]"
	if buttons(b.kbs[101]) != plain || buttons(b.kbs[102]) != plain || len(dataLike) > 64 || len(dataDislike) > 64 {
		t.Fatalf("buttons %s %s", buttons(b.kbs[101]), buttons(b.kbs[102]))
	}
	// Alarms get none.
	a.Raise(ctx, "test", "t", "d", 0)
	if len(b.sent) != 2 {
		t.Fatalf("alarm went through SendID: %v", b.sent)
	}
	foreignChat := press(5, 102, reader, dataLike)
	foreignChat.CallbackQuery.Message.Chat = telegram.Chat{ID: -7, Type: "group"}
	bot := press(6, 102, reader, dataLike)
	bot.CallbackQuery.From.IsBot = true
	inline := press(7, 102, reader, dataLike)
	inline.CallbackQuery.Message = nil // identified by inline_message_id
	b.pages[0] = []telegram.Update{
		press(1, 102, reader, dataDislike), // the digest shows both items
		press(2, 101, reader, dataDislike),
		press(3, 101, reader, dataLike), // changed mind: liked
		press(4, 102, 6, dataLike),      // someone else
		foreignChat,
		bot,
		inline,
		press(8, 102, reader, "v:+1;item=2"), // unknown data
		press(9, 777, reader, dataLike),      // unknown message
	}
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	liked, disliked, err := a.Store.Feedback(ctx, 20)
	if err != nil || fmt.Sprint(liked) != "[Huge]" || fmt.Sprint(disliked) != "[Mid]" {
		t.Fatalf("liked=%q disliked=%q err=%v", liked, disliked, err)
	}
	// Every click is answered; each message gets one edit, for its last vote.
	want := "[q1: Saved 👎 q2: Saved 👎 q3: Saved 👍 q4: Not counted q5: Not counted q6: Not counted q7: Not counted q8: Not counted q9: Not counted]"
	if fmt.Sprint(b.answers) != want {
		t.Fatalf("answers %q", b.answers)
	}
	if fmt.Sprint(b.edits) != "[102: [👍=v:+1 👎 ✓=v:-1] 101: [👍 ✓=v:+1 👎=v:-1]]" {
		t.Fatalf("edits %q", b.edits)
	}
	// A reaction still works on a message with buttons.
	b.pages[0] = []telegram.Update{react(10, 101, reader, "", "👎")}
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if _, disliked, _ := a.Store.Feedback(ctx, 20); fmt.Sprint(disliked) != "[Huge Mid]" {
		t.Fatalf("disliked=%q", disliked)
	}
}

func TestFeedbackButtonsWithoutFeedback(t *testing.T) {
	m := &fakeModel{scores: map[string]int{"Huge": 10}}
	a, sent := newApp(t, m, []store.Item{item("1", "Huge")})
	if err := a.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Feedback off: the ping goes through Send, which has no buttons.
	if len(*sent) != 1 {
		t.Fatalf("sent %q", *sent)
	}
}

func TestFeedbackClickAnswerFailures(t *testing.T) {
	m := &fakeModel{scores: map[string]int{"Huge": 10}}
	a, _ := newApp(t, m, []store.Item{item("1", "Huge")})
	b := withFeedback(a)
	ctx := context.Background()
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	// Late answers and failed edits neither fail the poll nor lose the vote.
	b.answerErr = &telegram.APIError{Code: 400, Description: "Bad Request: query is too old and response timeout expired or query ID is invalid"}
	b.editErr = errors.New("telegram: http 502: Bad Gateway")
	b.pages[0] = []telegram.Update{press(1, 101, reader, dataLike)}
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if liked, _, _ := a.Store.Feedback(ctx, 20); fmt.Sprint(liked) != "[Huge]" || len(b.answers) != 1 || len(b.edits) != 1 {
		t.Fatalf("liked=%q answers=%q edits=%q", liked, b.answers, b.edits)
	}
	b.answerErr = errors.New("telegram: http 502: Bad Gateway")
	b.pages[0] = []telegram.Update{press(2, 101, reader, dataDislike)}
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if _, disliked, _ := a.Store.Feedback(ctx, 20); fmt.Sprint(disliked) != "[Huge]" {
		t.Fatalf("disliked=%q", disliked)
	}
	// Telegram sends the same page again (confirmation lost): same result.
	b.answerErr, b.editErr = nil, nil
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if liked, disliked, _ := a.Store.Feedback(ctx, 20); len(liked) != 0 || fmt.Sprint(disliked) != "[Huge]" {
		t.Fatalf("replay: liked=%q disliked=%q", liked, disliked)
	}
	if b.edits[len(b.edits)-1] != "101: [👍=v:+1 👎 ✓=v:-1]" {
		t.Fatalf("edits %q", b.edits)
	}
}

func TestFeedbackClicksUnansweredOnStoreFailure(t *testing.T) {
	a, _ := newApp(t, &fakeModel{}, nil)
	b := withFeedback(a)
	b.pages[0] = []telegram.Update{press(1, 101, reader, dataLike)}
	a.Store.Close()
	if err := a.readFeedback(context.Background()); err == nil {
		t.Fatal("want store error")
	}
	// Not stored: not answered or marked, and the click comes back.
	if len(b.answers)+len(b.edits) != 0 || fmt.Sprint(b.offsets) != "[0]" {
		t.Fatalf("answers %q edits %q offsets %v", b.answers, b.edits, b.offsets)
	}
}

func TestFeedbackSlowTelegramSkipsAnswers(t *testing.T) {
	m := &fakeModel{scores: map[string]int{"Huge": 10}}
	a, _ := newApp(t, m, []store.Item{item("1", "Huge")})
	b := withFeedback(a)
	ctx := context.Background()
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	// Telegram hangs on answers and edits; each hang uses up clickTimeout of
	// the feedback time, which starts with room for one call only.
	left := clickTimeout + clickReserve + clickTimeout - time.Second
	a.until = func(time.Time) time.Duration { return left }
	hang := func(ctx context.Context) error {
		start := time.Now()
		<-ctx.Done()
		if d := time.Since(start); d > clickTimeout+time.Second {
			t.Errorf("call hung for %v", d)
		}
		left -= clickTimeout
		return ctx.Err()
	}
	f := a.Feedback
	answer, edit := f.Answer, f.EditKeyboard
	f.Answer = func(ctx context.Context, id, text string) error { answer(ctx, id, text); return hang(ctx) }
	f.EditKeyboard = func(ctx context.Context, mid int64, kb *telegram.InlineKeyboard) error {
		edit(ctx, mid, kb)
		return hang(ctx)
	}
	b.pages[0] = []telegram.Update{press(1, 101, reader, dataDislike), press(2, 101, reader, dataLike)}
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	// The votes are stored and the page confirmed; one answer was tried, the
	// other answer and the edit were skipped.
	if liked, _, _ := a.Store.Feedback(ctx, 20); fmt.Sprint(liked) != "[Huge]" {
		t.Fatalf("liked=%q", liked)
	}
	if fmt.Sprint(b.offsets) != "[0 0 3]" || len(b.answers) != 1 || len(b.edits) != 0 {
		t.Fatalf("offsets %v answers %q edits %q", b.offsets, b.answers, b.edits)
	}
}
