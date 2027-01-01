package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

func TestSend(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/botTOKEN/sendMessage" {
			http.Error(w, `{"ok":false,"description":"bad path"}`, 404)
			return
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Token: "TOKEN", ChatID: "123"}
	if err := c.Send(context.Background(), "<b>hi</b>"); err != nil {
		t.Fatal(err)
	}
	if got["chat_id"] != "123" || got["parse_mode"] != "HTML" || got["text"] != "<b>hi</b>" || got["reply_markup"] != nil {
		t.Fatalf("bad request %v", got)
	}
}

func TestSendAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		w.Write([]byte(`{"ok":false,"description":"Bad Request: can't parse entities"}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Token: "TOKEN", ChatID: "1"}
	err := c.Send(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "can't parse entities") {
		t.Fatalf("want API error, got %v", err)
	}
}

func TestSendNetworkErrorHidesToken(t *testing.T) {
	c := &Client{HTTP: http.DefaultClient, BaseURL: "http://127.0.0.1:1", Token: "SECRET123", ChatID: "1"}
	err := c.Send(context.Background(), "x")
	if err == nil || strings.Contains(err.Error(), "SECRET123") {
		t.Fatalf("error must not contain token: %v", err)
	}
}

func TestSplit(t *testing.T) {
	text := strings.Repeat("a", 6) + "\n" + strings.Repeat("b", 6) + "\n" + strings.Repeat("c", 25)
	parts := Split(text, 10)
	want := []string{"aaaaaa", "bbbbbb", "cccccccccc", "cccccccccc", "ccccc"}
	if strings.Join(parts, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q", parts)
	}
	if got := Split("a\nb", 10); len(got) != 1 || got[0] != "a\nb" {
		t.Fatalf("got %q", got)
	}
	end := 0
	for i, p := range SplitParts(text, 10) {
		if p.Text != parts[i] || p.Text != text[p.Start:p.End] || p.Start < end {
			t.Fatalf("part %d: %+v", i, p)
		}
		end = p.End
	}
}

func TestSplitKeepsHTMLAndRunesWhole(t *testing.T) {
	link := `<a href="https://e.com/?a=1&amp;b=2">HN</a>`
	line := "• " + strings.Repeat("é", 30) + " " + link + " " + link + " " + link
	for limit := len(link); limit <= len(line); limit++ {
		parts := Split(line, limit)
		if got := strings.Join(parts, " "); strings.ReplaceAll(got, " ", "") != strings.ReplaceAll(line, " ", "") {
			t.Fatalf("limit %d: content changed: %q", limit, parts)
		}
		for _, p := range parts {
			if len(p) > limit || !utf8.ValidString(p) || strings.Count(p, "<a ") != strings.Count(p, "</a>") ||
				strings.Count(p, "&") != strings.Count(p, ";") {
				t.Fatalf("limit %d: bad part %q", limit, p)
			}
		}
	}
	// A single element longer than limit can only be cut inside it, but
	// never inside a rune.
	for _, p := range Split(strings.Repeat("é", 10), 5) {
		if !utf8.ValidString(p) || len(p) > 5 {
			t.Fatalf("bad part %q", p)
		}
	}
}

func TestIsRejected(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&APIError{Code: 400, Description: "Bad Request: can't parse entities: unclosed tag"}, true},
		{&APIError{Code: 400, Description: "Bad Request: message is too long"}, true},
		{fmt.Errorf("wrapped: %w", &APIError{Code: 400, Description: "Bad Request: message text is empty"}), true},
		{&APIError{Code: 400, Description: "Bad Request: chat not found"}, false},
		{&APIError{Code: 429, Description: "Too Many Requests: retry after 5"}, false},
		{&APIError{Code: 403, Description: "Forbidden: bot was blocked by the user"}, false},
		{errors.New("can't parse entities"), false},
	}
	for _, tc := range cases {
		if got := IsRejected(tc.err); got != tc.want {
			t.Errorf("IsRejected(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestSendFallsBackToPlainText(t *testing.T) {
	// plain: how the plain-text resend ends.
	for _, plain := range []string{"ok", "rejected", "down"} {
		var reqs []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var m map[string]any
			json.NewDecoder(r.Body).Decode(&m)
			reqs = append(reqs, m)
			switch {
			case m["parse_mode"] == "HTML" || plain == "rejected":
				w.WriteHeader(400)
				w.Write([]byte(`{"ok":false,"description":"Bad Request: can't parse entities"}`))
			case plain == "down":
				w.WriteHeader(502)
				w.Write([]byte(`{"ok":false,"description":"Bad Gateway"}`))
			default:
				w.Write([]byte(`{"ok":true}`))
			}
		}))
		c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Token: "T", ChatID: "1"}
		err := c.Send(context.Background(), `<b>A &amp; B</b> <a href="https://e.com/?a=1&amp;b=2">HN</a>`)
		srv.Close()
		if len(reqs) != 2 || reqs[1]["parse_mode"] != nil || reqs[1]["text"] != "A & B HN https://e.com/?a=1&b=2" {
			t.Fatalf("plain %s: bad requests %v", plain, reqs)
		}
		if (plain == "ok") != (err == nil) || (plain == "rejected") != IsRejected(err) {
			t.Fatalf("plain %s: err %v (rejected=%v)", plain, err, IsRejected(err))
		}
	}
}

func TestPlainTextClipsUTF16(t *testing.T) {
	s := PlainText(strings.Repeat("😀", MaxLen))
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	if n > MaxLen || !strings.HasSuffix(s, "…") {
		t.Fatalf("len %d", n)
	}
}

func TestSendHonorsRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		retryAfter int
		wantOK     bool
		wantCalls  int
	}{
		{1, true, 2},     // waits 1s, then succeeds
		{3600, false, 1}, // too long to wait: fails at once
	} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls++; calls == 1 {
				w.WriteHeader(429)
				fmt.Fprintf(w, `{"ok":false,"description":"Too Many Requests","parameters":{"retry_after":%d}}`, tc.retryAfter)
				return
			}
			w.Write([]byte(`{"ok":true}`))
		}))
		c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Token: "T", ChatID: "1"}
		start := time.Now()
		err := c.Send(context.Background(), "hi")
		srv.Close()
		if (err == nil) != tc.wantOK || calls != tc.wantCalls {
			t.Fatalf("retry_after=%d: err=%v calls=%d", tc.retryAfter, err, calls)
		}
		if tc.wantOK && time.Since(start) < time.Second {
			t.Fatalf("retry_after=%d: did not wait", tc.retryAfter)
		}
	}
}

func TestSendRetryAfterStopsOnContext(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(429)
		w.Write([]byte(`{"ok":false,"description":"Too Many Requests","parameters":{"retry_after":30}}`))
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Token: "T", ChatID: "1"}
	if err := c.Send(ctx, "hi"); err == nil || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestSendIDReturnsMessageID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true,"result":{"message_id":42,"chat":{"id":1,"type":"private"}}}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Token: "T", ChatID: "1"}
	if id, err := c.SendID(context.Background(), "hi", nil); err != nil || id != 42 {
		t.Fatalf("id=%d err=%v", id, err)
	}
}

func TestUpdates(t *testing.T) {
	var reqs []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/botTOKEN/getUpdates" {
			http.Error(w, `{"ok":false,"description":"bad path"}`, 404)
			return
		}
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		reqs = append(reqs, m)
		w.Write([]byte(`{"ok":true,"result":[
			{"update_id":7,"message":{"message_id":3,"from":{"id":5,"is_bot":false},"chat":{"id":5,"type":"private"},"date":100,"text":"/good","reply_to_message":{"message_id":2,"text":"x"}}},
			{"update_id":8,"message_reaction":{"chat":{"id":5,"type":"private"},"message_id":2,"user":{"id":5},"date":101,
				"old_reaction":[],"new_reaction":[{"type":"emoji","emoji":"👍"}]}},
			{"update_id":9,"callback_query":{"id":"q1","from":{"id":5,"is_bot":false},"chat_instance":"ci",
				"message":{"message_id":2,"from":{"id":99,"is_bot":true},"chat":{"id":5,"type":"private"},"date":100,"text":"x",
					"reply_markup":{"inline_keyboard":[[{"text":"👍","callback_data":"v:+1"}]]}},"data":"v:+1"}}]}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Token: "TOKEN", ChatID: "5"}
	ups, err := c.Updates(context.Background(), 0)
	if err != nil || len(ups) != 3 {
		t.Fatalf("ups=%+v err=%v", ups, err)
	}
	m, r := ups[0].Message, ups[1].MessageReaction
	if ups[0].UpdateID != 7 || m == nil || m.ReplyTo == nil || m.ReplyTo.MessageID != 2 || m.From.ID != 5 || m.Chat.Type != "private" || m.Text != "/good" {
		t.Fatalf("bad message %+v", ups[0])
	}
	if r == nil || r.MessageID != 2 || r.User.ID != 5 || len(r.NewReaction) != 1 || r.NewReaction[0].Emoji != "👍" {
		t.Fatalf("bad reaction %+v", ups[1])
	}
	if q := ups[2].CallbackQuery; q == nil || q.ID != "q1" || q.From.ID != 5 || q.Message == nil || q.Message.MessageID != 2 ||
		q.Message.Chat.ID != 5 || q.Data != "v:+1" {
		t.Fatalf("bad callback query %+v", ups[2])
	}
	if _, err := c.Updates(context.Background(), 9); err != nil {
		t.Fatal(err)
	}
	// offset only when given; reactions must be asked for explicitly, and
	// allowed_updates replaces the previous list, so it names all three.
	if _, ok := reqs[0]["offset"]; ok || reqs[1]["offset"] != float64(9) || reqs[0]["timeout"] != float64(0) ||
		reqs[0]["limit"] != float64(UpdatesLimit) || fmt.Sprint(reqs[0]["allowed_updates"]) != "[message message_reaction callback_query]" {
		t.Fatalf("bad requests %v", reqs)
	}
}

func TestUpdatesErrorsHideToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(409)
		w.Write([]byte(`{"ok":false,"description":"Conflict: terminated by other getUpdates request"}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Token: "SECRET123", ChatID: "1"}
	var e *APIError
	if _, err := c.Updates(context.Background(), 0); !errors.As(err, &e) || e.Code != 409 || strings.Contains(err.Error(), "SECRET123") {
		t.Fatalf("err %v", err)
	}
	c = &Client{HTTP: http.DefaultClient, BaseURL: "http://127.0.0.1:1", Token: "SECRET123", ChatID: "1"}
	if _, err := c.Updates(context.Background(), 0); err == nil || strings.Contains(err.Error(), "SECRET123") {
		t.Fatalf("error must not contain token: %v", err)
	}
}

func TestSendKeyboardAlsoOnPlainText(t *testing.T) {
	var reqs []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		reqs = append(reqs, m)
		if m["parse_mode"] == "HTML" {
			w.WriteHeader(400)
			w.Write([]byte(`{"ok":false,"description":"Bad Request: can't parse entities"}`))
			return
		}
		w.Write([]byte(`{"ok":true,"result":{"message_id":7}}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Token: "T", ChatID: "1"}
	kb := &InlineKeyboard{Rows: [][]Button{{{Text: "👍", Data: "v:+1"}, {Text: "👎", Data: "v:-1"}}}}
	if id, err := c.SendID(context.Background(), "<b>x", kb); err != nil || id != 7 {
		t.Fatalf("id=%d err=%v", id, err)
	}
	want := `map[inline_keyboard:[[map[callback_data:v:+1 text:👍] map[callback_data:v:-1 text:👎]]]]`
	if len(reqs) != 2 || fmt.Sprint(reqs[0]["reply_markup"]) != want || fmt.Sprint(reqs[1]["reply_markup"]) != want {
		t.Fatalf("bad requests %v", reqs)
	}
}

func TestAnswerCallbackAndEditKeyboard(t *testing.T) {
	var reqs []string
	desc := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		reqs = append(reqs, r.URL.Path+" "+fmt.Sprint(m))
		if desc != "" {
			w.WriteHeader(400)
			fmt.Fprintf(w, `{"ok":false,"description":%q}`, desc)
			return
		}
		w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Token: "SECRET123", ChatID: "5"}
	ctx := context.Background()
	kb := &InlineKeyboard{Rows: [][]Button{{{Text: "👍 ✓", Data: "v:+1"}}}}
	if err := c.AnswerCallback(ctx, "q1", "Saved 👍"); err != nil {
		t.Fatal(err)
	}
	if err := c.EditKeyboard(ctx, 42, kb); err != nil {
		t.Fatal(err)
	}
	if err := c.React(ctx, 43, "👌"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/botSECRET123/answerCallbackQuery map[callback_query_id:q1 text:Saved 👍]",
		"/botSECRET123/editMessageReplyMarkup map[chat_id:5 message_id:42 reply_markup:map[inline_keyboard:[[map[callback_data:v:+1 text:👍 ✓]]]]]",
		"/botSECRET123/setMessageReaction map[chat_id:5 message_id:43 reaction:[map[emoji:👌 type:emoji]]]",
	}
	if strings.Join(reqs, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests\n%s", strings.Join(reqs, "\n"))
	}
	// The same keyboard again is not an error; a late answer is recognized.
	desc = "Bad Request: message is not modified: specified new message content and reply markup are exactly the same"
	if err := c.EditKeyboard(ctx, 42, kb); err != nil {
		t.Fatal(err)
	}
	desc = "Bad Request: query is too old and response timeout expired or query ID is invalid"
	err := c.AnswerCallback(ctx, "q1", "")
	if !IsQueryTooOld(err) || IsQueryTooOld(errors.New(desc)) || strings.Contains(err.Error(), "SECRET123") {
		t.Fatalf("err %v", err)
	}
	desc = "Bad Request: message to edit not found"
	if err := c.EditKeyboard(ctx, 42, kb); err == nil || IsQueryTooOld(err) || strings.Contains(err.Error(), "SECRET123") {
		t.Fatalf("err %v", err)
	}
	c = &Client{HTTP: http.DefaultClient, BaseURL: "http://127.0.0.1:1", Token: "SECRET123", ChatID: "5"}
	for _, err := range []error{c.AnswerCallback(ctx, "q", ""), c.EditKeyboard(ctx, 1, kb), c.React(ctx, 1, "👌")} {
		if err == nil || strings.Contains(err.Error(), "SECRET123") {
			t.Fatalf("error must not contain token: %v", err)
		}
	}
}

func TestSilent(t *testing.T) {
	var got []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		got = append(got, m["disable_notification"])
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":1}}`)
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Token: "t", ChatID: "1"}
	for _, ctx := range []context.Context{context.Background(), Silent(context.Background())} {
		if err := c.Send(ctx, "hi"); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 2 || got[0] != nil || got[1] != true {
		t.Fatalf("disable_notification: %v", got)
	}
}

func TestIsTemporary(t *testing.T) {
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		want   bool
	}{
		"429":        {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(429); w.Write([]byte(`{"ok":false}`)) }, true},
		"502":        {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(502); w.Write([]byte(`{"ok":false}`)) }, true},
		"proxy page": {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(504); w.Write([]byte(`<html>`)) }, true},
		"timeout":    {func(http.ResponseWriter, *http.Request) { time.Sleep(time.Second) }, true},
		"cut off": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "99")
			w.Write([]byte(`{"ok"`))
		}, true},
		"400":          {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(400); w.Write([]byte(`{"ok":false}`)) }, false},
		"401":          {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401); w.Write([]byte(`{"ok":false}`)) }, false},
		"409":          {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(409); w.Write([]byte(`{"ok":false}`)) }, false},
		"no JSON":      {func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`hi`)) }, false},
		"wrong result": {func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"ok":true,"result":1}`)) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(tc.answer)
			defer srv.Close()
			c := &Client{HTTP: &http.Client{Timeout: 300 * time.Millisecond}, BaseURL: srv.URL, Token: "SECRET123", ChatID: "1"}
			_, err := c.Updates(context.Background(), 0)
			if err == nil || IsTemporary(err) != tc.want || strings.Contains(err.Error(), "SECRET123") {
				t.Errorf("err %v, temporary %v, want %v", err, IsTemporary(err), tc.want)
			}
		})
	}
	if IsTemporary(nil) || IsTemporary(errors.New("x")) {
		t.Error("nil and other errors are not temporary")
	}
}
