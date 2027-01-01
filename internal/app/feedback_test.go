package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/newsagent/internal/llm"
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
	if err := a.ReadFeedback(ctx); err != nil {
		t.Fatal(err)
	}
	// Reads until an empty page, which confirms the last one.
	if fmt.Sprint(b.offsets) != "[0 12 13]" {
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
	if err := a.ReadFeedback(ctx); err != nil {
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
	if err := a.ReadFeedback(context.Background()); err == nil {
		t.Fatal("want store error")
	}
	// Not confirmed: the next poll gets the same updates again.
	if fmt.Sprint(b.offsets) != "[0]" {
		t.Fatalf("offsets %v", b.offsets)
	}
}

// The poll never reads updates: the feedback command is their only reader
// (a second one gets 409 Conflict). It still sends with buttons.
func TestPollDoesNotReadFeedback(t *testing.T) {
	m := &fakeModel{scores: map[string]int{"Huge": 10}}
	a, _ := newApp(t, m, []store.Item{item("1", "Huge")})
	b := withFeedback(a)
	b.pages[0] = []telegram.Update{react(1, 101, reader, "", "👍")}
	if err := a.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(b.offsets) != 0 || len(b.sent) != 1 || b.kbs[101] == nil {
		t.Fatalf("offsets %v sent %v", b.offsets, b.sent)
	}
	if liked, _, _ := a.Store.Feedback(context.Background(), 20); len(liked) != 0 {
		t.Fatalf("poll applied votes: %q", liked)
	}
}

func TestReadFeedbackError(t *testing.T) {
	a, _ := newApp(t, &fakeModel{}, nil)
	b := withFeedback(a)
	b.err = errors.New("telegram: http 409: Conflict")
	if err := a.ReadFeedback(context.Background()); err == nil || !strings.Contains(err.Error(), "feedback") {
		t.Fatalf("err=%v", err)
	}
	a.Feedback = nil // off: nothing to read
	if err := a.ReadFeedback(context.Background()); err != nil || len(b.offsets) != 1 {
		t.Fatalf("err=%v offsets %v", err, b.offsets)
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
	if err := a.ReadFeedback(ctx); err != nil {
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
	if err := a.ReadFeedback(ctx); err != nil {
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
	if err := a.ReadFeedback(ctx); err != nil {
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
	if err := a.ReadFeedback(ctx); err != nil {
		t.Fatal(err)
	}
	if liked, _, _ := a.Store.Feedback(ctx, 20); fmt.Sprint(liked) != "[Huge]" || len(b.answers) != 1 || len(b.edits) != 1 {
		t.Fatalf("liked=%q answers=%q edits=%q", liked, b.answers, b.edits)
	}
	b.answerErr = errors.New("telegram: http 502: Bad Gateway")
	b.pages[0] = []telegram.Update{press(2, 101, reader, dataDislike)}
	if err := a.ReadFeedback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, disliked, _ := a.Store.Feedback(ctx, 20); fmt.Sprint(disliked) != "[Huge]" {
		t.Fatalf("disliked=%q", disliked)
	}
	// Telegram sends the same page again (confirmation lost): same result.
	b.answerErr, b.editErr = nil, nil
	if err := a.ReadFeedback(ctx); err != nil {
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
	if err := a.ReadFeedback(context.Background()); err == nil {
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
	// The run's deadline (a.until stands in for the time left before it).
	rctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	if err := a.ReadFeedback(rctx); err != nil {
		t.Fatal(err)
	}
	// The votes are stored and the page confirmed; one answer was tried, the
	// other answer and the edit were skipped.
	if liked, _, _ := a.Store.Feedback(ctx, 20); fmt.Sprint(liked) != "[Huge]" {
		t.Fatalf("liked=%q", liked)
	}
	if fmt.Sprint(b.offsets) != "[0 3]" || len(b.answers) != 1 || len(b.edits) != 0 {
		t.Fatalf("offsets %v answers %q edits %q", b.offsets, b.answers, b.edits)
	}
}

// numberedApp returns an app with feedback on whose digest has 4 lines in
// one message: A and B (one story), C, D, E.
func numberedApp(t *testing.T) (*App, *fakeBot) {
	t.Helper()
	m := &fakeModel{scores: map[string]int{"A": 7, "B": 7, "C": 7, "D": 7, "E": 7}, sections: []llm.Section{{Heading: "H", Entries: []llm.Entry{
		{Text: "ab", ItemIDs: []int64{1, 2}}, {Text: "c", ItemIDs: []int64{3}}, {Text: "d", ItemIDs: []int64{4}}, {Text: "e", ItemIDs: []int64{5}}}}}}
	a, _ := newApp(t, m, []store.Item{item("1", "A"), item("2", "B"), item("3", "C"), item("4", "D"), item("5", "E")})
	b := withFeedback(a)
	ctx := context.Background()
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Digest(ctx, store.Daily); err != nil {
		t.Fatal(err)
	}
	if len(b.sent) != 1 || b.kbs[101] != nil {
		t.Fatalf("want one digest message without buttons, got %v", b.sent)
	}
	return a, b
}

func TestDigestLinesNumberedOnlyWithFeedback(t *testing.T) {
	_, b := numberedApp(t)
	got := b.sent[101]
	for i, l := range []string{"\n1. ab ", "\n2. c ", "\n3. d ", "\n4. e "} {
		if !strings.Contains(got, l) {
			t.Fatalf("line %d not numbered: %q", i+1, got)
		}
	}
	if strings.Contains(got, bullet) {
		t.Fatalf("bullet left: %q", got)
	}
	m := &fakeModel{scores: map[string]int{"A": 7}}
	a, sent := newApp(t, m, []store.Item{item("1", "A")})
	if err := a.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.Digest(context.Background(), store.Daily); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 1 || !strings.Contains((*sent)[0], "\n"+bullet+"Things") || strings.Contains((*sent)[0], "1. ") {
		t.Fatalf("feedback off: %q", *sent)
	}
}

func TestFeedbackNumberedReplies(t *testing.T) {
	a, b := numberedApp(t)
	ctx := context.Background()
	var reacted []string
	a.Feedback.React = func(_ context.Context, mid int64, emoji string) error {
		reacted = append(reacted, fmt.Sprintf("%d %s", mid, emoji))
		return nil
	}
	group := reply(8, 101, reader, "/good 2")
	group.Message.Chat = telegram.Chat{ID: -7, Type: "group"}
	bot := reply(9, 101, reader, "/good 2")
	bot.Message.From.IsBot = true
	var many []string
	for i := 1; i <= maxVoteLines+1; i++ {
		many = append(many, fmt.Sprint(i))
	}
	b.pages[0] = []telegram.Update{
		reply(1, 101, reader, "/good 1 3"),              // A, B (one line) and D
		reply(2, 101, reader, "/bad@newsbot 3 03 3 99"), // D only: repeats, 99 out of range
		reply(3, 101, reader, "/good 2;4"),              // not whole numbers
		reply(4, 101, reader, "/good 2 and 4"),          // a word among numbers
		reply(5, 101, reader, "/good -2"),               // not a whole number
		reply(6, 101, reader, "/good 0 5"),              // no such lines
		reply(7, 101, 6, "/good 2"),                     // someone else
		group, bot,
		reply(10, 101, reader, "/good "+strings.Join(many, " ")), // too many
		reply(11, 101, reader, "/good"),                          // bare: 5 items, not counted
		reply(12, 0, reader, "/good"),                            // bare, not a reply
		reply(13, 777, reader, "/good 2"),                        // unknown message
		reply(14, 101, reader, "/bad 99999999999999999999999"),   // out of range
	}
	for range 2 { // Telegram sends the same page again: same result
		if err := a.ReadFeedback(ctx); err != nil {
			t.Fatal(err)
		}
		liked, disliked, err := a.Store.Feedback(ctx, 20)
		if err != nil || fmt.Sprint(liked) != "[B A]" || fmt.Sprint(disliked) != "[D]" {
			t.Fatalf("liked=%q disliked=%q err=%v", liked, disliked, err)
		}
	}
	// Only the counted numbered replies are confirmed.
	if fmt.Sprint(reacted) != "[1001 👌 1002 👌 1001 👌 1002 👌]" {
		t.Fatalf("reactions %q", reacted)
	}
	// A later vote replaces an earlier one; a failed confirmation neither
	// fails the poll nor loses the vote.
	a.Feedback.React = func(context.Context, int64, string) error { return errors.New("telegram: http 502: Bad Gateway") }
	b.pages[0] = []telegram.Update{reply(20, 101, reader, "/good 3")}
	if err := a.ReadFeedback(ctx); err != nil {
		t.Fatal(err)
	}
	if liked, disliked, _ := a.Store.Feedback(ctx, 20); fmt.Sprint(liked) != "[D B A]" || len(disliked) != 0 {
		t.Fatalf("liked=%q disliked=%q", liked, disliked)
	}
}

// A numbered vote that is not a reply is on the latest digest sent before
// the message's date: not a ping, an alarm or a later digest.
func TestFeedbackNumberedWithoutReply(t *testing.T) {
	a, b := numberedApp(t) // digest 101 at now: 1. A B, 2. C, 3. D, 4. E
	ctx := context.Background()
	cur := now
	a.Now = func() time.Time { return cur }
	m := a.Model.(*fakeModel)
	m.scores["Huge"], m.scores["F"] = 10, 7
	a.Sources = []Source{{Name: "feed", Fetch: func(context.Context) ([]store.Item, func(context.Context) error, error) {
		return []store.Item{item("9", "Huge"), item("10", "F")}, nil, nil
	}}}
	cur = now.Add(10 * time.Minute)
	if err := a.Poll(ctx); err != nil { // ping 102
		t.Fatal(err)
	}
	a.Raise(ctx, "test", "Alarm", "detail", 0) // alarms are not recorded
	cur = now.Add(20 * time.Minute)
	m.sections = []llm.Section{{Heading: "H", Entries: []llm.Entry{{Text: "f", ItemIDs: []int64{7}}}}}
	if err := a.Digest(ctx, store.Hourly); err != nil { // digest 103: 1. F
		t.Fatal(err)
	}
	if len(b.sent) != 3 || !strings.Contains(b.sent[102], "Huge") || !strings.HasPrefix(b.sent[103], "🕐") || !strings.Contains(b.sent[103], "1. f ") {
		t.Fatalf("want ping 102 and digest 103, got %v", b.sent)
	}
	var reacted []string
	a.Feedback.React = func(_ context.Context, mid int64, emoji string) error {
		reacted = append(reacted, fmt.Sprintf("%d %s", mid, emoji))
		return nil
	}
	at := func(u telegram.Update, d time.Duration) telegram.Update {
		u.Message.Date = now.Add(d).Unix()
		return u
	}
	other := reply(7, 0, 6, "/good 3")
	cur = now.Add(30 * time.Minute)
	b.pages[0] = []telegram.Update{
		at(reply(1, 0, reader, "/good 1"), -time.Minute),      // before any digest
		at(reply(2, 0, reader, "/good 2"), 5*time.Minute),     // 101: C
		at(reply(3, 0, reader, "/bad 1, 4"), 15*time.Minute),  // after the ping, before 103: 101: A B, E
		at(reply(4, 0, reader, "/good 1"), 20*time.Minute),    // 103, sent the same second: F
		at(reply(5, 0, reader, "/good"), 25*time.Minute),      // bare: ignored
		at(reply(6, 0, reader, "/bad 2 3"), 25*time.Minute),   // 103 has no line 2 or 3
		at(other, 25*time.Minute),                             // someone else
		at(reply(8, 101, reader, "/good 3"), 26*time.Minute),  // reply: 101: D
		at(reply(9, 0, reader, "/good 2;3"), 27*time.Minute),  // malformed
		at(reply(10, 0, reader, "/good 4"), 28*time.Minute),   // 103 has no line 4
		at(reply(11, 0, reader, "/good 1 4"), 29*time.Minute), // a later vote wins: F, line 4 out of range
	}
	for range 2 { // Telegram sends the same page again: same result
		if err := a.ReadFeedback(ctx); err != nil {
			t.Fatal(err)
		}
		liked, disliked, err := a.Store.Feedback(ctx, 20)
		if err != nil || fmt.Sprint(liked) != "[F D C]" || fmt.Sprint(disliked) != "[E B A]" {
			t.Fatalf("liked=%q disliked=%q err=%v", liked, disliked, err)
		}
	}
	// Only the counted numbered votes are confirmed.
	if fmt.Sprint(reacted) != "[1002 👌 1003 👌 1004 👌 1008 👌 1011 👌 1002 👌 1003 👌 1004 👌 1008 👌 1011 👌]" {
		t.Fatalf("reactions %q", reacted)
	}
}

func TestCommand(t *testing.T) {
	for _, c := range []struct {
		text  string
		val   int
		lines string
		bad   bool
	}{
		{"/good", 1, "[]", false},
		{" /BAD@newsbot please", -1, "[]", false},
		{"/good 3 7", 1, "[3 7]", false},
		{"/good 3,7", 1, "[3 7]", false},
		{"/good 3, 7", 1, "[3 7]", false},
		{"/good 3,,7,", 1, "[3 7]", false},
		{"/good , 3 ,7 , ", 1, "[3 7]", false},
		{"/good thanks, mate", 1, "[]", false},
		{"/good 3;7", 0, "[]", true},
		{"/bad@newsbot  5\n5 05", -1, "[5]", false},
		{"/good 1.5", 0, "[]", true},
		{"/good ３", 0, "[]", true}, // only ASCII digits
		{"/good 3 #7", 0, "[]", true},
		{"/good3", 0, "[]", false},
		{"hello 3", 0, "[]", false},
		{"/good 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 20 1", 1, "[1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20]", false},
		{"/good 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21", 0, "[]", true},
	} {
		val, lines, err := command(c.text)
		if val != c.val || fmt.Sprint(lines) != c.lines || (err != nil) != c.bad {
			t.Errorf("%q: val=%d lines=%v err=%v", c.text, val, lines, err)
		}
	}
}

// longDigestApp returns an app with feedback on whose digest has n lines,
// line i showing item (i-1)%10+1 (titles T1..T10) with text "E<i> " and
// pad bytes, so the digest is split into several messages.
func longDigestApp(t *testing.T, n, pad int) *App {
	t.Helper()
	var entries []llm.Entry
	var items []store.Item
	scores := map[string]int{}
	for i := 1; i <= 10; i++ {
		title := fmt.Sprint("T", i)
		scores[title] = 7
		items = append(items, item(fmt.Sprint(i), title))
	}
	for i := 1; i <= n; i++ {
		entries = append(entries, llm.Entry{Text: fmt.Sprint("E", i, " ", strings.Repeat("x", pad)), ItemIDs: []int64{int64((i-1)%10 + 1)}})
	}
	m := &fakeModel{scores: scores, sections: []llm.Section{{Heading: "Long", Entries: entries}}}
	a, _ := newApp(t, m, items)
	if err := a.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	return a
}

// lineNumbers returns the numbers that start the lines of a digest message.
func lineNumbers(msg string) []int {
	var out []int
	for _, l := range strings.Split(msg, "\n") {
		if n, rest, ok := strings.Cut(l, ". E"); ok {
			if v, err := strconv.Atoi(n); err == nil && strings.HasPrefix(rest, strings.Split(l, ". ")[0]+" ") {
				out = append(out, v)
			}
		}
	}
	return out
}

// Lines are numbered straight through all messages of a digest (also past
// 99, and no part grows past chunkLimit); a numbered vote replying to any
// of them, or sent without a reply, picks lines of the whole digest.
func TestDigestNumberedThrough(t *testing.T) {
	const lines = 150
	a := longDigestApp(t, lines, 60)
	b := withFeedback(a)
	ctx := context.Background()
	if err := a.Digest(ctx, store.Daily); err != nil {
		t.Fatal(err)
	}
	if len(b.sent) < 3 {
		t.Fatalf("want 3+ messages, got %d", len(b.sent))
	}
	next := 1
	for mid := int64(101); mid <= 100+int64(len(b.sent)); mid++ {
		p := b.sent[mid]
		if len(p) > chunkLimit || strings.Contains(p, bullet) {
			t.Fatalf("message %d: %d bytes or bullet left", mid, len(p))
		}
		for _, n := range lineNumbers(p) {
			if n != next {
				t.Fatalf("message %d: line %d, want %d", mid, n, next)
			}
			next++
		}
	}
	if next != lines+1 {
		t.Fatalf("numbered %d lines, want %d", next-1, lines)
	}
	var reacted []string
	a.Feedback.React = func(_ context.Context, mid int64, emoji string) error {
		reacted = append(reacted, fmt.Sprintf("%d %s", mid, emoji))
		return nil
	}
	last := 100 + int64(len(b.sent))
	b.pages[0] = []telegram.Update{
		reply(1, 102, reader, "/good 1"),                    // line 1 (message 101) by reply to 102: T1
		reply(2, 101, reader, "/good 149"),                  // last message's line: T9
		reply(3, 0, reader, "/bad 2 105"),                   // no reply, split digest: T2, T5
		reply(4, last, reader, "/bad 151"),                  // out of range
		reply(5, 0, reader, "/good 0 "+fmt.Sprint(lines+1)), // out of range
	}
	for range 2 { // Telegram sends the same page again: same result
		if err := a.ReadFeedback(ctx); err != nil {
			t.Fatal(err)
		}
		liked, disliked, err := a.Store.Feedback(ctx, 20)
		if err != nil || fmt.Sprint(liked) != "[T9 T1]" || fmt.Sprint(disliked) != "[T5 T2]" {
			t.Fatalf("liked=%q disliked=%q err=%v", liked, disliked, err)
		}
	}
	if fmt.Sprint(reacted) != "[1001 👌 1002 👌 1003 👌 1001 👌 1002 👌 1003 👌]" {
		t.Fatalf("reactions %q", reacted)
	}
}

// A rejected part's lines keep their numbers in the other parts and can't
// be voted on; its items stay pending.
func TestDigestNumberedRejectedPart(t *testing.T) {
	a := longDigestApp(t, 8, 590)
	b := withFeedback(a)
	ctx := context.Background()
	sendID := a.Feedback.SendID
	a.Feedback.SendID = func(ctx context.Context, s string, kb *telegram.InlineKeyboard) (int64, error) {
		if strings.Contains(s, "E1 ") {
			return 0, &telegram.APIError{Code: 400, Description: "Bad Request: message is too long"}
		}
		return sendID(ctx, s, kb)
	}
	if err := a.Digest(ctx, store.Daily); err == nil || len(b.sent) != 1 {
		t.Fatalf("want one part rejected and one sent, err=%v sent=%v", err, b.sent)
	}
	p := b.sent[101]
	nums := lineNumbers(p)
	if len(nums) == 0 || nums[0] == 1 || len(p) > chunkLimit {
		t.Fatalf("second part not numbered on: %v %q", nums, p)
	}
	first := fmt.Sprint(nums[0])
	b.pages[0] = []telegram.Update{reply(1, 0, reader, "/good "+first), reply(2, 101, reader, "/bad 1")}
	for range 2 {
		if err := a.ReadFeedback(ctx); err != nil {
			t.Fatal(err)
		}
		if liked, disliked, _ := a.Store.Feedback(ctx, 20); fmt.Sprint(liked) != "[T"+first+"]" || len(disliked) != 0 {
			t.Fatalf("line %s: liked %q disliked %q", first, liked, disliked)
		}
	}
	pending, err := a.Store.PendingDigest(ctx, false, a.DigestScore, 0, now.Add(-digestWindow), digestMaxItems, digestMaxAlways)
	if err != nil || len(pending) == 0 || pending[0].Title != "T1" {
		t.Fatalf("rejected part's items not pending: %v err=%v", pending, err)
	}
}

// Digests recorded before lines were numbered through (no digest id) keep
// their per-message numbers; a vote without a reply on such a split digest
// is ignored.
func TestFeedbackOldSplitDigest(t *testing.T) {
	a, b := numberedApp(t) // digest 101: 1. A B, 2. C, 3. D, 4. E
	ctx := context.Background()
	for _, m := range []store.Sent{
		{MessageID: 201, Items: []int64{1, 3}, Lines: [][]int64{{1}, {3}}, Parts: 2},
		{MessageID: 202, Items: []int64{4}, Lines: [][]int64{{4}}, Parts: 2},
	} {
		if err := a.Store.RecordMessage(ctx, m, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	at := func(u telegram.Update) telegram.Update {
		u.Message.Date = now.Add(2 * time.Minute).Unix()
		return u
	}
	b.pages[0] = []telegram.Update{
		at(reply(1, 202, reader, "/good 1")), // 202's line 1: D
		at(reply(2, 202, reader, "/good 2")), // 202 has one line
		at(reply(3, 0, reader, "/bad 1")),    // old split digest: ignored
		at(reply(4, 101, reader, "/bad 2")),  // C
	}
	if err := a.ReadFeedback(ctx); err != nil {
		t.Fatal(err)
	}
	if liked, disliked, _ := a.Store.Feedback(ctx, 20); fmt.Sprint(liked) != "[D]" || fmt.Sprint(disliked) != "[C]" {
		t.Fatalf("liked %q disliked %q", liked, disliked)
	}
}

func TestPartLines(t *testing.T) {
	// Line 1 is cut over parts 1 and 2; line 2 is in part 2. Part 2 starts
	// inside line 1: only line 2 belongs to it.
	msg := "T\n1. aaaa bbbb\n2. cc"
	spans := []span{{2, 15, []int64{1, 2}}, {16, 21, []int64{3}}}
	for _, c := range []struct {
		p      telegram.Part
		before int
		lines  string
	}{
		{telegram.Part{Text: msg[:10], Start: 0, End: 10}, 0, "[[1 2]]"},
		{telegram.Part{Text: msg[11:], Start: 11, End: len(msg)}, 1, "[[3]]"},
		{telegram.Part{Text: msg, Start: 0, End: len(msg)}, 0, "[[1 2] [3]]"},
	} {
		before, lines := partLines(spans, c.p)
		if before != c.before || fmt.Sprint(lines) != c.lines {
			t.Errorf("part %d-%d: %d %v", c.p.Start, c.p.End, before, lines)
		}
	}
}

func TestDigestNearMisses(t *testing.T) {
	ctx := context.Background()
	m := &fakeModel{scores: map[string]int{"Top": 8, "Five": 5, "Four": 4, "Five2": 5, "Three": 3, "Dup": 5, "Steer": 5, "Old": 5},
		duplicates: map[string]bool{"Dup": true}, steering: map[string]bool{"Steer": true}}
	mention := item("m", "Mention")
	mention.Mention = true
	m.scores["Mention"] = 5
	var items []store.Item
	for i, title := range []string{"Top", "Five", "Four", "Five2", "Three", "Dup", "Steer"} {
		items = append(items, item(strconv.Itoa(i), title))
	}
	a, _ := newApp(t, m, append(items, mention))
	b := withFeedback(a)
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	last := func() string { return b.sent[b.nextID] }
	count := func(s string) int { // near misses shown in s
		_, near, ok := strings.Cut(s, "Just missed")
		if !ok {
			return 0
		}
		return strings.Count(near, "sum F")
	}

	// Off by default, and never in an hourly update.
	msg, _, _ := a.renderDigest("T", nil, nil, a.nearMisses(ctx, store.Daily, now), now)
	a.NearMisses = 2
	hourly, _, _ := a.renderDigest("T", nil, nil, a.nearMisses(ctx, store.Hourly, now), now)
	if count(msg) != 0 || count(hourly) != 0 {
		t.Fatalf("near misses shown: %q %q", msg, hourly)
	}

	if err := a.Digest(ctx, store.Daily); err != nil {
		t.Fatal(err)
	}
	first := last()
	_, near, _ := strings.Cut(first, "Just missed")
	if count(first) != 2 || !strings.Contains(near, "\n2. sum F") || !strings.Contains(near, "\n3. sum F") || strings.Contains(near, "sum Dup") {
		t.Fatalf("want 2 numbered near misses: %q", first)
	}
	// They are neither quota items nor sent stories.
	srcs, err := a.Store.DigestSources(ctx, false, now.Add(-time.Hour))
	if err != nil || srcs["feed"] != 1 {
		t.Fatalf("digest sources %v %v", srcs, err)
	}
	if titles, err := a.SentTitles(ctx, false, now.Add(time.Minute)); err != nil || len(titles) != 1 || titles[0] != "Top" {
		t.Fatalf("sent titles %q %v", titles, err)
	}
	// A vote on the whole message is not about its near misses.
	b.pages[0] = []telegram.Update{react(1, b.nextID, reader, "", "👍"), press(2, b.nextID, reader, dataDislike)}
	if err := a.ReadFeedback(ctx); err != nil {
		t.Fatal(err)
	}
	if liked, disliked, err := a.Store.Feedback(ctx, 10); err != nil || len(liked) != 0 || len(disliked) != 1 || disliked[0] != "Top" || b.kbs[b.nextID] == nil {
		t.Fatalf("whole message: liked %q, disliked %q, %v, buttons %s", liked, disliked, err, buttons(b.kbs[b.nextID]))
	}
	// A vote on a line counts for that item.
	b.pages[0] = []telegram.Update{reply(1, b.nextID, reader, "/good 3")}
	if err := a.ReadFeedback(ctx); err != nil {
		t.Fatal(err)
	}
	liked, _, err := a.Store.Feedback(ctx, 10)
	if err != nil || len(liked) != 1 || !strings.Contains(near, "3. sum "+liked[0]+" ") {
		t.Fatalf("liked %q %v, digest %q", liked, err, near)
	}

	// Without other items nothing is sent; then only the third one is left.
	sentBefore := b.nextID
	if err := a.Digest(ctx, store.Daily); err != nil || b.nextID != sentBefore {
		t.Fatalf("digest of near misses only: %v", err)
	}
	if err := a.Store.Set(ctx, kvLastDigest, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.Insert(ctx, []store.Item{item("new", "New")}, now); err != nil {
		t.Fatal(err)
	}
	m.scores["New"] = 8
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Digest(ctx, store.Daily); err != nil {
		t.Fatal(err)
	}
	if count(last()) != 1 {
		t.Fatalf("want the one left: %q", last())
	}
	_, rest, _ := strings.Cut(last(), "Just missed")
	for _, title := range []string{"Five ", "Four ", "Five2 "} {
		if strings.Contains(near, "sum "+title) == strings.Contains(rest, "sum "+title) {
			t.Errorf("%s: shown twice or never: %q then %q", title, near, rest)
		}
	}
	// Shown ones stay out of the digest, whatever its threshold becomes.
	a.DigestScore = 4
	if pending, err := a.Store.PendingDigest(ctx, false, 4, 0, now.Add(-time.Hour), 50, 10); err != nil || slices.ContainsFunc(pending, func(it store.Item) bool { return strings.HasPrefix(it.Title, "F") }) {
		t.Fatalf("near miss pending again: %+v %v", pending, err)
	}
}

// A temporary Telegram error fails the run only if no vote check worked for
// feedbackGrace; it is recorded either way. Other errors always fail it.
func TestReadFeedbackTemporaryError(t *testing.T) {
	temporary, conflict := &telegram.APIError{Code: 502}, &telegram.APIError{Code: 409}
	for name, tc := range map[string]struct {
		lastOK time.Duration // ago; 0: never
		err    error
		fails  bool
	}{
		"recent":            {time.Minute, temporary, false},
		"just in time":      {feedbackGrace - time.Second, temporary, false},
		"too old":           {feedbackGrace, temporary, true},
		"never":             {0, temporary, true},
		"clock was ahead":   {-time.Hour, temporary, true},
		"conflict":          {time.Minute, conflict, true},
		"unauthorized":      {time.Minute, &telegram.APIError{Code: 401}, true},
		"other error":       {time.Minute, errors.New("bad result"), true},
		"second page fails": {time.Minute, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := newApp(t, &fakeModel{}, nil)
			b := withFeedback(a)
			clock := now.Add(-tc.lastOK)
			a.Now = func() time.Time { return clock }
			if tc.lastOK != 0 {
				if err := a.ReadFeedback(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			ok := clock.Unix()
			clock = now
			b.err = tc.err
			if tc.err == nil {
				a.Feedback.Updates = func(_ context.Context, offset int64) ([]telegram.Update, error) {
					if offset == 0 {
						return []telegram.Update{react(1, 101, reader, "", "👍")}, nil
					}
					return nil, temporary
				}
			}
			if err := a.ReadFeedback(context.Background()); (err != nil) != tc.fails {
				t.Fatalf("err %v, want failure %v", err, tc.fails)
			}
			last, err := a.Store.Get(context.Background(), kvLastFeedback)
			if err != nil || tc.lastOK != 0 && parseUnix(last) != ok || tc.lastOK == 0 && last != "" {
				t.Errorf("last success %q, want unchanged (%v)", last, err)
			}
			if rec, err := a.Store.Get(context.Background(), kvLastError); err != nil || !strings.Contains(rec, `"run":"feedback"`) {
				t.Errorf("error not recorded: %q %v", rec, err)
			}
		})
	}
}

// Database errors fail the run at once.
func TestReadFeedbackStoreErrorAfterSuccess(t *testing.T) {
	a, _ := newApp(t, &fakeModel{}, nil)
	b := withFeedback(a)
	if err := a.ReadFeedback(context.Background()); err != nil {
		t.Fatal(err)
	}
	b.pages[0] = []telegram.Update{react(1, 101, reader, "", "👍")}
	a.Store.Close()
	if err := a.ReadFeedback(context.Background()); err == nil {
		t.Fatal("want store error")
	}
}
