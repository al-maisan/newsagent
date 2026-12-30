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

// xsServer answers advanced_search with the pages in pages (by cursor) and
// records the queries it got.
func xsServer(t *testing.T, pages map[string]string, status *int) (*httptest.Server, *[]string) {
	t.Helper()
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "k" || r.URL.Path != "/twitter/tweet/advanced_search" || r.URL.Query().Get("queryType") != "Latest" {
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
			body = `{"tweets":[],"has_next_page":false,"next_cursor":""}`
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &queries
}

func xsTweet(id, user string) string {
	return `{"id":"` + id + `","url":"https://x.com/` + user + `/status/` + id + `","text":"hi &amp; bye","createdAt":"Tue Nov 24 10:59:02 +0000 2026","likeCount":3,"retweetCount":1,"replyCount":2,"author":{"userName":"` + user + `"}}`
}

func TestXSearchFetch(t *testing.T) {
	pages := map[string]string{
		// Not sorted by id: the newest id is in the middle.
		"":   `{"tweets":[` + xsTweet("1005", "alice") + `,` + xsTweet("1009", "bob") + `],"has_next_page":true,"next_cursor":"c2"}`,
		"c2": `{"tweets":[` + xsTweet("1001", "alice") + `],"has_next_page":false,"next_cursor":""}`,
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
	if qs[0].key == qs[1].key || x.queries()[0].key != qs[0].key {
		t.Fatal("query keys must be distinct and stable")
	}
}

func TestXSearchErrorKeepsSinceID(t *testing.T) {
	pages := map[string]string{"": `{"tweets":[` + xsTweet("2002", "alice") + `],"has_next_page":true,"next_cursor":"c2"}`}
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
	pages := map[string]string{"": `{"tweets":[` + xsTweet("1001", "alice") + `,` + xsTweet("1002", "alice") + `],"has_next_page":false,"next_cursor":""}`}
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
	pages := map[string]string{"": `{"tweets":[` + xsTweet("3001", "Bell") + `,` + xsTweet("3002", "other") + `],"has_next_page":false,"next_cursor":""}`}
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
	repost := `{"id":"5009","text":"RT @orig: short…","createdAt":"Tue Nov 24 06:21:32 +0000 2026","likeCount":617,"isRetweet":true,
		"author":{"userName":"Bell"},
		"retweeted_tweet":{"id":"4001","text":"the full original text","createdAt":"Mon Nov 20 02:12:15 +0000 2026","likeCount":617,"retweetCount":9,"replyCount":4,"author":{"userName":"orig"}}}`
	broken := `{"id":"5005","text":"RT @gone: x","createdAt":"Tue Nov 24 05:00:00 +0000 2026","isRetweet":true,"author":{"userName":"Bell"}}`
	pages := map[string]string{"": `{"tweets":[` + repost + `,` + broken + `],"has_next_page":false,"next_cursor":""}`}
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
	quote := `{"id":"6001","text":"Yup.","createdAt":"Sat Dec 12 21:18:00 +0000 2026","isQuote":true,"author":{"userName":"eastdakota"},
		"quoted_tweet":{"id":"6000","text":"Bitcoiners underestimate &amp; AI risk","author":{"userName":"the_nassar"}}}`
	// A repost of a quote: the original's quoted post is kept.
	repost := `{"id":"6003","text":"RT @eastdakota: Yup.","createdAt":"Sat Dec 12 22:00:00 +0000 2026","isRetweet":true,"author":{"userName":"bell"},
		"retweeted_tweet":{"id":"6002","text":"Nope.","createdAt":"Sat Dec 12 21:30:00 +0000 2026","author":{"userName":"eastdakota"},
			"quoted_tweet":{"id":"6000","text":"AI risk","author":{"userName":"the_nassar"}}}}`
	// Quoted post not available.
	gone := `{"id":"6004","text":"Sure.","createdAt":"Sat Dec 12 23:00:00 +0000 2026","isQuote":true,"author":{"userName":"eastdakota"}}`
	pages := map[string]string{"": `{"tweets":[` + quote + `,` + repost + `,` + gone + `],"has_next_page":false,"next_cursor":""}`}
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
