package sources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/newsagent/internal/store"
)

// xsServer answers searches with the pages in pages (by cursor) and
// records the queries it got.
func xsServer(t *testing.T, pages map[string]string, status *int) (*httptest.Server, *[]string) {
	t.Helper()
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" || r.URL.Path != "/twitter/search" || r.URL.Query().Get("type") != "Latest" {
			http.Error(w, `{"error":"bad request"}`, 400)
			return
		}
		queries = append(queries, r.URL.Query().Get("query"))
		if status != nil && *status != 0 {
			http.Error(w, `{"error":"x"}`, *status)
			return
		}
		body, ok := pages[r.URL.Query().Get("cursor")]
		if !ok {
			body = `{"tweets":[],"next_cursor":null}`
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &queries
}

func xsTweet(id, user string) string {
	return `{"id_str":"` + id + `","text":null,"full_text":"hi &amp; bye","tweet_created_at":"2026-11-24T10:59:02.000000Z","favorite_count":3,"retweet_count":1,"reply_count":2,"user":{"screen_name":"` + user + `"},"quoted_status":null,"retweeted_status":null}`
}

func TestXSearchFetch(t *testing.T) {
	pages := map[string]string{
		// Not sorted by id: the newest id is in the middle.
		"":   `{"tweets":[` + xsTweet("1005", "alice") + `,` + xsTweet("1009", "bob") + `],"next_cursor":"c2"}`,
		"c2": `{"tweets":[` + xsTweet("1001", "alice") + `],"next_cursor":null}`,
	}
	srv, queries := xsServer(t, pages, nil)
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"Alice", "bob"},
		ExcludeReplies: true, MinInterval: 15 * time.Minute, MaxPerDay: 100}
	kv := memKV{}
	now := time.Date(2026, 11, 24, 11, 0, 0, 0, time.UTC)
	items, p, err := x.Fetch(context.Background(), kv, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[1].ExtID != "1009" || items[1].Source != "x" || items[1].Title != "@bob: hi & bye" ||
		items[1].URL != "https://x.com/bob/status/1009" || !items[1].Published.Equal(time.Date(2026, 11, 24, 10, 59, 2, 0, time.UTC)) ||
		!strings.Contains(items[1].Text, "likes 3, reposts 1, replies 2") ||
		!items[1].Metrics || items[1].Points != 3 || items[1].Reposts != 1 || items[1].Comments != 2 {
		t.Fatalf("bad items %+v", items)
	}
	first := (*queries)[0]
	if len(*queries) != 2 || !strings.HasPrefix(first, "(from:alice OR from:bob) -filter:replies since_time:") {
		t.Fatalf("bad first queries %q", *queries)
	}
	q := x.queries()[0]
	if kv[kvXSReads+"2026-11-24"] != "3" {
		t.Fatalf("spend not saved: %v", kv)
	}
	// The since id is left to the caller, to save after storing the items.
	if kv[kvXSSince+q.key] != "" || len(p) != 1 || p[kvXSSince+q.key] != "1009" {
		t.Fatalf("since id: kv %q, progress %v", kv[kvXSSince+q.key], p)
	}
	if err := p.Save(context.Background(), kv); err != nil {
		t.Fatal(err)
	}

	// Too early: no request.
	if items, _, err := x.Fetch(context.Background(), kv, now.Add(5*time.Minute)); items != nil || !errors.Is(err, ErrSkipped) || len(*queries) != 2 {
		t.Fatalf("polled before min_interval: %q", *queries)
	}
	// Next poll: only posts newer than the newest seen.
	for k := range pages {
		delete(pages, k)
	}
	if items, _, err := x.Fetch(context.Background(), kv, now.Add(20*time.Minute)); err != nil || len(items) != 0 {
		t.Fatalf("second poll: %v %v", items, err)
	}
	if got := (*queries)[2]; got != "(from:alice OR from:bob) -filter:replies since_id:1009" {
		t.Fatalf("bad follow-up query %q", got)
	}
}

func TestXSearchQueriesFit(t *testing.T) {
	var accounts []string
	for i := range 60 {
		accounts = append(accounts, fmt.Sprintf("account_%07d", i)) // 15 chars, the maximum
	}
	x := &XSearch{Accounts: accounts, ExcludeReplies: true}
	qs := x.queries()
	if len(qs) < 2 {
		t.Fatalf("want several queries, got %d", len(qs))
	}
	var seen []string
	for _, q := range qs {
		if n := len(q.text + " since_id:99999999999999999999"); n > xsMaxQuery {
			t.Fatalf("query too long: %d", n)
		}
		for _, part := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(q.text, "(from:"), ") -filter:replies"), " OR from:") {
			seen = append(seen, part)
		}
	}
	slices.Sort(seen)
	if !slices.Equal(seen, accounts) {
		t.Fatalf("accounts lost or repeated: %d of %d", len(seen), len(accounts))
	}
	searches := x.Searches()
	for i, name := range []string{"search 1", "search 2"} {
		if !strings.Contains(qs[i].text, "from:"+accounts[i*30]) || searches[accounts[i*30]] != name {
			t.Errorf("%s: %q is in %q", name, accounts[i*30], searches[accounts[i*30]])
		}
	}
	if len(searches) != len(accounts) {
		t.Errorf("searches of %d accounts, want %d", len(searches), len(accounts))
	}
	if qs[0].key == qs[1].key || x.queries()[0].key != qs[0].key {
		t.Fatal("query keys must be distinct and stable")
	}
}

func TestXSearchErrorKeepsSinceID(t *testing.T) {
	pages := map[string]string{"": `{"tweets":[` + xsTweet("2002", "alice") + `],"next_cursor":"c2"}`}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "c2" {
			http.Error(w, `{"detail":"retry"}`, 503)
			return
		}
		fmt.Fprint(w, pages[""])
	}))
	defer srv.Close()
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"alice"}, MinInterval: time.Minute, MaxPerDay: 100}
	kv := memKV{}
	items, p, err := x.Fetch(context.Background(), kv, time.Now())
	if err != nil || len(items) != 1 {
		t.Fatalf("page 1 must be kept: %v %v", items, err)
	}
	if v := kv[kvXSSince+x.queries()[0].key]; v != "" || len(p) != 0 {
		t.Fatalf("since_id advanced after a failed page: %q %v", v, p)
	}
}

func TestXSearchDailyCap(t *testing.T) {
	srv, queries := xsServer(t, map[string]string{}, nil)
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"alice"}, MinInterval: time.Minute, MaxPerDay: 50}
	now := time.Date(2026, 11, 24, 11, 0, 0, 0, time.UTC)
	kv := memKV{kvXSReads + "2026-11-24": "50", kvXSReads + "2026-11-23": "9"}
	if items, _, err := x.Fetch(context.Background(), kv, now); items != nil || !errors.Is(err, ErrSkipped) || len(*queries) != 0 {
		t.Fatalf("read over the daily cap: %v %v %q", items, err, *queries)
	}
	if _, ok := kv[kvXSReads+"2026-11-23"]; ok {
		t.Error("old counter not dropped")
	}
	kv[kvXSReads+"2026-11-24"] = "junk"
	if _, _, err := x.Fetch(context.Background(), kv, now); err == nil {
		t.Fatal("corrupt counter must fail closed")
	}
}

func TestXSearchAlarms(t *testing.T) {
	status := 402
	srv, _ := xsServer(t, map[string]string{}, &status)
	rec := &recAlarms{}
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"alice"}, MinInterval: time.Minute, MaxPerDay: 100, Alarms: rec}
	kv := memKV{}
	now := time.Date(2026, 11, 24, 11, 0, 0, 0, time.UTC)
	poll := func() error {
		now = now.Add(time.Hour)
		rec.raised, rec.cleared, rec.repeats = nil, nil, nil
		_, _, err := x.Fetch(context.Background(), kv, now)
		return err
	}
	if err := poll(); err == nil || !slices.Contains(rec.raised, AlarmXSearchCredits) || slices.Contains(rec.cleared, AlarmXSearchCredits) {
		t.Fatalf("402: err=%v raised=%v cleared=%v", err, rec.raised, rec.cleared)
	}
	status = 401
	if poll(); !slices.Contains(rec.raised, AlarmXSearchAuth) {
		t.Fatalf("401 must raise the auth alarm: %v", rec.raised)
	}
	status = 0
	if err := poll(); err != nil || !slices.Contains(rec.cleared, AlarmXSearchCredits) || !slices.Contains(rec.cleared, AlarmXSearchAuth) {
		t.Fatalf("success must clear both: err=%v cleared=%v", err, rec.cleared)
	}
	kv[kvXSReads+now.Add(time.Hour).Format("2006-01-02")] = "100"
	for range 2 { // raised on every capped poll; Alarms sends it once (repeat 0)
		if err := poll(); !errors.Is(err, ErrSkipped) || !slices.Equal(rec.raised, []string{AlarmXSearchDailyCap}) ||
			rec.repeats[0] != 0 || slices.Contains(rec.cleared, AlarmXSearchDailyCap) {
			t.Fatalf("used-up cap: err=%v raised=%v repeats=%v cleared=%v", err, rec.raised, rec.repeats, rec.cleared)
		}
	}
	now = now.Add(24 * time.Hour) // next UTC day
	if err := poll(); err != nil || !slices.Contains(rec.cleared, AlarmXSearchDailyCap) || len(rec.raised) != 0 {
		t.Fatalf("new day must clear the cap alarm: err=%v raised=%v cleared=%v", err, rec.raised, rec.cleared)
	}
}

// The poll that uses up the budget alarms at once: the next poll may already
// be on the next UTC day.
func TestXSearchDailyCapReachedDuringPoll(t *testing.T) {
	pages := map[string]string{"": `{"tweets":[` + xsTweet("1001", "alice") + `,` + xsTweet("1002", "alice") + `],"next_cursor":null}`}
	srv, _ := xsServer(t, pages, nil)
	rec := &recAlarms{}
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"alice"}, MinInterval: time.Minute, MaxPerDay: 100, Alarms: rec}
	kv := memKV{kvXSReads + "2026-11-24": "98"}
	items, _, err := x.Fetch(context.Background(), kv, time.Date(2026, 11, 24, 23, 50, 0, 0, time.UTC))
	if err != nil || len(items) != 2 || !slices.Equal(rec.raised, []string{AlarmXSearchDailyCap}) || rec.repeats[0] != 0 {
		t.Fatalf("err=%v items=%d raised=%v repeats=%v", err, len(items), rec.raised, rec.repeats)
	}
}

func TestXSearchAlwaysDigest(t *testing.T) {
	pages := map[string]string{"": `{"tweets":[` + xsTweet("3001", "Bell") + `,` + xsTweet("3002", "other") + `],"next_cursor":null}`}
	srv, _ := xsServer(t, pages, nil)
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"bell", "other"}, AlwaysDigest: []string{"bell"},
		MinInterval: time.Minute, MaxPerDay: 100}
	items, _, err := x.Fetch(context.Background(), memKV{}, time.Now())
	if err != nil || len(items) != 2 {
		t.Fatal(items, err)
	}
	if items[0].Priority != store.PriorityDigest || items[1].Priority != "" {
		t.Fatalf("priorities: %q %q", items[0].Priority, items[1].Priority)
	}
}

func TestXSearchReposts(t *testing.T) {
	repost := `{"id_str":"5009","full_text":"RT @orig: short…","tweet_created_at":"2026-11-24T06:21:32.000000Z","favorite_count":617,
		"user":{"screen_name":"Bell"},
		"retweeted_status":{"id_str":"4001","full_text":"the full original text","tweet_created_at":"2026-11-20T02:12:15.000000Z","favorite_count":617,"retweet_count":9,"reply_count":4,"user":{"screen_name":"orig"}}}`
	broken := `{"id_str":"5005","full_text":"RT @gone: x","tweet_created_at":"2026-11-24T05:00:00.000000Z","user":{"screen_name":"Bell"}}`
	pages := map[string]string{"": `{"tweets":[` + repost + `,` + broken + `],"next_cursor":null}`}
	srv, queries := xsServer(t, pages, nil)
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"bell"}, AlwaysDigest: []string{"bell"},
		IncludeReposts: true, ExcludeReplies: true, MinInterval: time.Minute, MaxPerDay: 100}
	kv := memKV{}
	items, p, err := x.Fetch(context.Background(), kv, time.Now())
	if err != nil || len(items) != 2 {
		t.Fatal(items, err)
	}
	if q := (*queries)[0]; !strings.HasPrefix(q, "(from:bell) -filter:replies include:nativeretweets since_time:") {
		t.Fatalf("bad query %q", q)
	}
	it := items[0]
	if it.ExtID != "4001" || it.URL != "https://x.com/orig/status/4001" || it.Title != "@Bell reposted @orig: the full original text" ||
		it.Author != "Bell" || it.Priority != store.PriorityDigest || !strings.Contains(it.Text, "reposts 9, replies 4") ||
		it.Points != 617 || it.Reposts != 9 || it.Comments != 4 ||
		!it.Published.Equal(time.Date(2026, 11, 24, 6, 21, 32, 0, time.UTC)) ||
		!it.OriginalPublished.Equal(time.Date(2026, 11, 20, 2, 12, 15, 0, time.UTC)) {
		t.Fatalf("bad repost item %+v", it)
	}
	// No original attached: kept as the plain repost.
	if strings.Contains(it.Text, "quoting") {
		t.Fatalf("quote added to a repost: %q", it.Text)
	}
	if items[1].ExtID != "5005" || items[1].Title != "@Bell: RT @gone: x" || !items[1].OriginalPublished.IsZero() {
		t.Fatalf("bad fallback %+v", items[1])
	}
	// since_id follows the repost ids, not the original's.
	if p[kvXSSince+x.queries()[0].key] != "5009" {
		t.Fatalf("since_id %v", p)
	}
}

func TestXSearchQuotes(t *testing.T) {
	quote := `{"id_str":"6001","full_text":"Yup.","tweet_created_at":"2026-12-12T21:18:00.000000Z","is_quote_status":true,"user":{"screen_name":"eastdakota"},
		"quoted_status":{"id_str":"6000","full_text":"Bitcoiners underestimate &amp; AI risk","user":{"screen_name":"the_nassar"}}}`
	// A repost of a quote: the original's quoted post is kept.
	repost := `{"id_str":"6003","full_text":"RT @eastdakota: Yup.","tweet_created_at":"2026-12-12T22:00:00.000000Z","user":{"screen_name":"bell"},
		"retweeted_status":{"id_str":"6002","full_text":"Nope.","tweet_created_at":"2026-12-12T21:30:00.000000Z","user":{"screen_name":"eastdakota"},
			"quoted_status":{"id_str":"6000","full_text":"AI risk","user":{"screen_name":"the_nassar"}}}}`
	// Quoted post not available.
	gone := `{"id_str":"6004","full_text":"Sure.","tweet_created_at":"2026-12-12T23:00:00.000000Z","is_quote_status":true,"user":{"screen_name":"eastdakota"}}`
	pages := map[string]string{"": `{"tweets":[` + quote + `,` + repost + `,` + gone + `],"next_cursor":null}`}
	srv, _ := xsServer(t, pages, nil)
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"eastdakota", "bell"}, IncludeReposts: true, MinInterval: time.Minute, MaxPerDay: 100}
	items, _, err := x.Fetch(context.Background(), memKV{}, time.Now())
	if err != nil || len(items) != 3 {
		t.Fatal(items, err)
	}
	if items[0].Title != "@eastdakota: Yup." || !strings.HasPrefix(items[0].Text, "Yup. [quoting @the_nassar: Bitcoiners underestimate & AI risk] (likes") {
		t.Fatalf("bad quote %+v", items[0])
	}
	if items[1].ExtID != "6002" || !strings.HasPrefix(items[1].Text, "Nope. [quoting @the_nassar: AI risk] (likes") {
		t.Fatalf("bad reposted quote %+v", items[1])
	}
	if !strings.HasPrefix(items[2].Text, "Sure. (likes") {
		t.Fatalf("bad quote without quoted post %+v", items[2])
	}
}

// The read position of the twitterapi.io version (same key, same post ids)
// is used on: no second first read and no gap.
func TestXSearchKeepsOldPosition(t *testing.T) {
	srv, queries := xsServer(t, map[string]string{}, nil)
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"Alice", "bob"}, IncludeReposts: true, ExcludeReplies: true, MinInterval: time.Minute, MaxPerDay: 100}
	kv := memKV{"xs_since:a313063f37d6a584": "2001"}
	if _, _, err := x.Fetch(context.Background(), kv, time.Now()); err != nil {
		t.Fatal(err)
	}
	if want := "(from:alice OR from:bob) -filter:replies include:nativeretweets since_id:2001"; len(*queries) != 1 || (*queries)[0] != want {
		t.Fatalf("queries %q, want %q", *queries, want)
	}
}

// The last page can carry a cursor; the empty page after it ends the search.
func TestXSearchStopsAtEmptyPage(t *testing.T) {
	pages := map[string]string{
		"":   `{"tweets":[` + xsTweet("2001", "alice") + `],"next_cursor":"c2"}`,
		"c2": `{"tweets":[],"next_cursor":"c3"}`,
	}
	srv, queries := xsServer(t, pages, nil)
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"alice"}, MinInterval: time.Minute, MaxPerDay: 100}
	items, p, err := x.Fetch(context.Background(), memKV{}, time.Now())
	if err != nil || len(items) != 1 || len(*queries) != 2 || p[kvXSSince+x.queries()[0].key] != "2001" {
		t.Fatalf("items=%d queries=%d progress=%v err=%v", len(items), len(*queries), p, err)
	}
}

// A 200 without a tweets list is an error, not "nothing new".
func TestXSearchNoTweetsList(t *testing.T) {
	srv, _ := xsServer(t, map[string]string{"": `{"status":"error","message":"x"}`}, nil)
	rec := &recAlarms{}
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"alice"}, MinInterval: time.Minute, MaxPerDay: 100, Alarms: rec}
	if _, p, err := x.Fetch(context.Background(), memKV{}, time.Now()); err == nil || len(p) != 0 || slices.Contains(rec.cleared, AlarmXSearchCredits) {
		t.Fatalf("progress=%v cleared=%v err=%v", p, rec.cleared, err)
	}
}

// Posts without an id or author are an error, not "nothing new".
func TestXSearchNoUsablePosts(t *testing.T) {
	srv, _ := xsServer(t, map[string]string{"": `{"tweets":[{"id":1,"full_text":"x"}],"next_cursor":null}`}, nil)
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"alice"}, MinInterval: time.Minute, MaxPerDay: 100}
	if items, p, err := x.Fetch(context.Background(), memKV{}, time.Now()); err == nil || len(items) != 0 || len(p) != 0 {
		t.Fatalf("items=%v progress=%v err=%v", items, p, err)
	}
}

// ctxKV fails once its context is done, like the real store.
type ctxKV struct{ memKV }

func (k ctxKV) Set(ctx context.Context, key, v string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return k.memKV.Set(ctx, key, v)
}

// A hanging API ends the whole fetch at its deadline; page 1 and the
// counters are kept, the read position is not moved.
func TestXSearchFetchDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") != "" {
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, `{"tweets":[`+xsTweet("2001", "alice")+`],"next_cursor":"c2"}`)
	}))
	defer srv.Close()
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"alice"}, MinInterval: time.Minute, MaxPerDay: 100, fetchTimeout: 500 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	kv := ctxKV{memKV{}}
	now := time.Now()
	items, p, err := x.Fetch(ctx, kv, now)
	if err != nil || len(items) != 1 || len(p) != 0 || ctx.Err() != nil {
		t.Fatalf("items=%d progress=%v err=%v ctx=%v", len(items), p, err, ctx.Err())
	}
	if kv.memKV[XSearchReadsKey(now)] != "1" || kv.memKV[kvXSLastPoll] == "" {
		t.Fatalf("counters not saved: %v", kv.memKV)
	}
}

func TestXSearchFeedOutcomes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Query().Get("query"), "account_0000000") {
			http.Error(w, `{"message":"busy"}`, 503)
			return
		}
		fmt.Fprint(w, `{"tweets":[],"next_cursor":null}`)
	}))
	defer srv.Close()
	var accounts []string
	for i := range 40 {
		accounts = append(accounts, fmt.Sprintf("account_%07d", i))
	}
	var got map[string]error
	x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: accounts, MinInterval: time.Minute, MaxPerDay: 100,
		Feeds: func(_ context.Context, o map[string]error) { got = o }}
	if _, _, err := x.Fetch(context.Background(), memKV{}, time.Now()); err != nil || len(got) != len(x.queries()) || got["search 1"] == nil || got["search 2"] != nil {
		t.Fatalf("err %v, outcomes %v", err, got)
	}
}

// The full addresses of links are in the text, also for quoted posts and
// reposts. Odd entities don't cost the answer.
func TestXSearchLinks(t *testing.T) {
	post := func(id, entities, more string) string {
		return `{"id_str":"` + id + `","full_text":"https://t.co/a","tweet_created_at":"2026-12-12T21:46:41.000000Z","user":{"screen_name":"bell"},"entities":` + entities + more + `}`
	}
	urls := func(addrs ...string) string {
		var us []string
		for _, a := range addrs {
			us = append(us, `{"url":"https://t.co/a","expanded_url":"`+a+`","display_url":"d","indices":[0,14]}`)
		}
		return `{"urls":[` + strings.Join(us, ",") + `],"hashtags":[]}`
	}
	long := "https://e.com/" + strings.Repeat("a", 300)
	for name, tc := range map[string]struct{ post, want string }{
		"link":     {post("1", urls(`https:\/\/lwn.net\/a?b=1`), ""), "https://t.co/a [links to https://lwn.net/a?b=1] (likes"},
		"at most":  {post("1", urls("https://e.com/1", "https://e.com/2", "https://e.com/3", "https://e.com/4"), ""), "https://t.co/a [links to https://e.com/1, https://e.com/2, https://e.com/3] (likes"},
		"long":     {post("1", urls(long), ""), "https://t.co/a [links to " + long[:200] + "…] (likes"},
		"no web":   {post("1", urls("javascript:alert(1)", "", "https://u:p@e.com/x"), ""), "https://t.co/a [links to https://e.com/x] (likes"},
		"none":     {post("1", urls(), ""), "https://t.co/a (likes"},
		"null":     {post("1", "null", ""), "https://t.co/a (likes"},
		"odd type": {post("1", "[]", ""), "https://t.co/a (likes"},
		"quote": {post("1", urls("https://x.com/zoe/status/2"), `,"quoted_status":`+post("2", urls("https://e.com/q"), "")),
			"https://t.co/a [quoting @bell: https://t.co/a] [quoted post links to https://e.com/q] (likes"},
		"repost": {post("1", urls(), `,"retweeted_status":`+post("2", urls("https://e.com/r"), "")), "https://t.co/a [links to https://e.com/r] (likes"},
	} {
		srv, _ := xsServer(t, map[string]string{"": `{"tweets":[` + tc.post + `],"next_cursor":null}`}, nil)
		x := &XSearch{Client: srv.Client(), BaseURL: srv.URL, Key: "k", Accounts: []string{"bell"}, IncludeReposts: true, MinInterval: time.Minute, MaxPerDay: 100}
		items, _, err := x.Fetch(context.Background(), memKV{}, time.Now())
		if err != nil || len(items) != 1 || !strings.HasPrefix(items[0].Text, tc.want) || strings.Contains(items[0].Title, "links to") {
			t.Errorf("%s: %v %+v, want text %q", name, err, items, tc.want)
		}
	}
}
