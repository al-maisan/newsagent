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
)

// tcoTransport sends requests for t.co to the test server; any other foreign
// host fails the test.
type tcoTransport struct {
	t    *testing.T
	host string
}

func (r tcoTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != r.host {
		if req.URL.Host != "t.co" {
			r.t.Errorf("opened %s", req.URL)
			return nil, errors.New("foreign host")
		}
		req = req.Clone(req.Context())
		req.URL.Scheme, req.URL.Host, req.URL.Path = "http", r.host, "/tco"+req.URL.Path
	}
	return http.DefaultTransport.RoundTrip(req)
}

const articleLink = `[{"expanded_url":"http:\/\/x.com\/i\/article\/77"}]`

func linkPost(id, user, urls, more string) string {
	return `{"id_str":"` + id + `","full_text":"https://t.co/a` + id + `","tweet_created_at":"2026-12-12T21:46:41.000000Z","favorite_count":3,"retweet_count":1,"reply_count":2,"user":{"screen_name":"` +
		user + `"},"entities":{"urls":` + urls + `}` + more + `}`
}

type articleTest struct {
	x      *XSearch
	kv     memKV
	alarms *fakeAlarmsX
	reqs   []string // article and t.co requests
}

type fakeAlarmsX struct{ raised, cleared []string }

func (f *fakeAlarmsX) Raise(_ context.Context, key, _, _ string, _ time.Duration) {
	f.raised = append(f.raised, key)
}
func (f *fakeAlarmsX) Clear(_ context.Context, key string) { f.cleared = append(f.cleared, key) }

const articleBody = `{"markdown_source":"article","article":{"title":"Big &amp; new","preview_text":"Pre"},"markdown":"![](https://e.com/i.png)\n\n## Intro\n\nIt starts here."}`

func newArticleTest(t *testing.T, tweets []string, answer func(w http.ResponseWriter, r *http.Request)) *articleTest {
	a := &articleTest{kv: memKV{}, alarms: &fakeAlarmsX{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/twitter/search":
			fmt.Fprint(w, `{"tweets":[`+strings.Join(tweets, ",")+`],"next_cursor":null}`)
		case strings.HasPrefix(r.URL.Path, "/tco/"):
			a.reqs = append(a.reqs, r.Method+" "+r.URL.Path)
			if r.Header.Get("Authorization") != "" {
				t.Error("key sent to t.co")
			}
			to := "https://x.com/i/article/77"
			if r.URL.Path == "/tco/a9" {
				to = "https://e.com/page"
			}
			w.Header().Set("Location", to)
			w.WriteHeader(http.StatusMovedPermanently)
		default:
			a.reqs = append(a.reqs, r.URL.Path)
			if r.Header.Get("Authorization") != "Bearer k" {
				t.Error("no key sent")
			}
			if answer != nil {
				answer(w, r)
				return
			}
			fmt.Fprint(w, articleBody)
		}
	}))
	t.Cleanup(srv.Close)
	client := &http.Client{Transport: tcoTransport{t, strings.TrimPrefix(srv.URL, "http://")}}
	a.x = &XSearch{Client: client, BaseURL: srv.URL, Key: "k", Accounts: []string{"bell"}, IncludeReposts: true,
		MinInterval: time.Minute, MaxPerDay: 100, MaxArticles: 50, Alarms: a.alarms}
	return a
}

func TestXSearchArticles(t *testing.T) {
	const counts = " (likes 3, reposts 1, replies 2)"
	repost := func(id, by, urls string) string {
		return linkPost(id, by, `[]`, `,"retweeted_status":`+linkPost("5", "zoe", urls, ""))
	}
	article := "## Intro It starts here." + counts
	for name, tc := range map[string]struct {
		tweets      []string
		answer      string
		title, text string
		reqs        []string
		used        string
	}{
		"article":         {[]string{linkPost("5", "bell", articleLink, "")}, "", "@bell: Big & new", article, []string{"/v2/twitter/article/5"}, "1"},
		"no urls":         {[]string{linkPost("5", "bell", "[]", "")}, "", "@bell: Big & new", article, []string{"HEAD /tco/a5", "/v2/twitter/article/5"}, "1"},
		"two reposts":     {[]string{repost("6", "bell", articleLink), repost("7", "bell", articleLink)}, "", "@bell reposted @zoe: Big & new", article, []string{"/v2/twitter/article/5"}, "1"},
		"ordinary link":   {[]string{linkPost("5", "bell", `[{"expanded_url":"https://e.com/i/article/1"}]`, "")}, "", "@bell: https://t.co/a5", "https://t.co/a5 [links to https://e.com/i/article/1]" + counts, nil, ""},
		"ordinary t.co":   {[]string{linkPost("9", "bell", "[]", "")}, "", "@bell: https://t.co/a9", "https://t.co/a9" + counts, []string{"HEAD /tco/a9"}, ""},
		"more than link":  {[]string{strings.Replace(linkPost("5", "bell", articleLink, ""), "https://t.co", "read https://t.co", 1)}, "", "@bell: read https://t.co/a5", "read https://t.co/a5 [links to http://x.com/i/article/77]" + counts, nil, ""},
		"tweet_text":      {[]string{linkPost("5", "bell", articleLink, "")}, `{"markdown_source":"tweet_text","article":null,"markdown":"no"}`, "@bell: https://t.co/a5", "https://t.co/a5 [links to http://x.com/i/article/77]" + counts, []string{"/v2/twitter/article/5"}, "1"},
		"only a preview":  {[]string{linkPost("5", "bell", articleLink, "")}, `{"markdown_source":"article","article":{"title":"","preview_text":"Pre"},"markdown":null}`, "@bell: Pre", "Pre" + counts, []string{"/v2/twitter/article/5"}, "1"},
		"long":            {[]string{linkPost("5", "bell", articleLink, "")}, `{"markdown_source":"article","article":{"title":"T"},"markdown":"` + strings.Repeat("a", 900) + `"}`, "@bell: T", strings.Repeat("a", maxTextRunes) + "…" + counts, []string{"/v2/twitter/article/5"}, "1"},
		"broken answer":   {[]string{linkPost("5", "bell", articleLink, "")}, `{`, "@bell: https://t.co/a5", "https://t.co/a5 [links to http://x.com/i/article/77]" + counts, []string{"/v2/twitter/article/5"}, "1"},
		"counts in title": {[]string{linkPost("5", "bell", articleLink, "")}, `{"markdown_source":"article","article":{"title":"T"},"markdown":"a (likes 9)"}`, "@bell: T", "a (likes 9)" + counts, []string{"/v2/twitter/article/5"}, "1"},
	} {
		t.Run(name, func(t *testing.T) {
			var answer func(http.ResponseWriter, *http.Request)
			if tc.answer != "" {
				answer = func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, tc.answer) }
			}
			a := newArticleTest(t, tc.tweets, answer)
			now := time.Now()
			items, p, err := a.x.Fetch(context.Background(), a.kv, now)
			if err != nil || len(items) != len(tc.tweets) || len(p) != 1 {
				t.Fatalf("%v %v %+v", err, p, items)
			}
			for _, it := range items {
				if it.Title != tc.title || it.Text != tc.text {
					t.Errorf("got %q / %q, want %q / %q", it.Title, it.Text, tc.title, tc.text)
				}
			}
			if used := a.kv[kvXSArticles+now.UTC().Format("2006-01-02")]; !slices.Equal(a.reqs, tc.reqs) || used != tc.used || len(a.alarms.raised) != 0 {
				t.Errorf("requests %q (want %q), counted %q, alarms %v", a.reqs, tc.reqs, used, a.alarms.raised)
			}
		})
	}
}

// A failed article keeps the post and the poll; 401, 402 and 403 raise the
// alarm and stop further requests. Error answers are not billed.
func TestXSearchArticleErrors(t *testing.T) {
	for status, tc := range map[int]struct {
		alarm string
		reqs  int
	}{404: {"", 2}, 500: {"", 2}, 402: {AlarmXSearchCredits, 1}, 401: {AlarmXSearchAuth, 1}, 403: {AlarmXSearchAuth, 1}} {
		a := newArticleTest(t, []string{linkPost("5", "bell", articleLink, ""), linkPost("6", "bell", articleLink, "")},
			func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "{}", status) })
		now := time.Now()
		items, p, err := a.x.Fetch(context.Background(), a.kv, now)
		if err != nil || len(items) != 2 || len(p) != 1 || items[0].Title != "@bell: https://t.co/a5" || len(a.reqs) != tc.reqs {
			t.Errorf("%d: %v %v %+v, requests %q", status, err, p, items, a.reqs)
		}
		if strings.Join(a.alarms.raised, ",") != tc.alarm || tc.alarm != "" && slices.Contains(a.alarms.cleared, tc.alarm) {
			t.Errorf("%d: alarms %+v, want %q", status, a.alarms, tc.alarm)
		}
		if used, ok := a.kv[kvXSArticles+now.UTC().Format("2006-01-02")]; ok {
			t.Errorf("%d: counted %q", status, used)
		}
	}
}

func TestXSearchArticleLimit(t *testing.T) {
	five := linkPost("5", "bell", articleLink, "")
	tweets := []string{five, linkPost("6", "bell", articleLink, ""), linkPost("7", "bell", "[]", `,"retweeted_status":`+five)}
	now := time.Now()
	today := kvXSArticles + now.UTC().Format("2006-01-02")
	for name, tc := range map[string]struct {
		max    int
		used   string
		titles string
		reqs   int
	}{
		"reached during poll": {3, "2", "@bell: Big & new|@bell: https://t.co/a6|@bell reposted @bell: Big & new", 1},
		"reached before":      {3, "3", "@bell: https://t.co/a5|@bell: https://t.co/a6|@bell reposted @bell: https://t.co/a5", 0},
		"bad counter":         {3, "x", "@bell: https://t.co/a5|@bell: https://t.co/a6|@bell reposted @bell: https://t.co/a5", 0},
		"off":                 {0, "", "@bell: https://t.co/a5|@bell: https://t.co/a6|@bell reposted @bell: https://t.co/a5", 0},
	} {
		a := newArticleTest(t, tweets, nil)
		a.x.MaxArticles = tc.max
		a.kv[today], a.kv[kvXSArticles+"2020-01-01"] = tc.used, "9"
		items, _, err := a.x.Fetch(context.Background(), a.kv, now)
		var titles []string
		for _, it := range items {
			titles = append(titles, it.Title)
		}
		if err != nil || strings.Join(titles, "|") != tc.titles || len(a.reqs) != tc.reqs {
			t.Errorf("%s: %v %q, requests %q", name, err, titles, a.reqs)
		}
		if _, old := a.kv[kvXSArticles+"2020-01-01"]; old != (tc.max == 0) {
			t.Errorf("%s: old counter kept: %v", name, old)
		}
	}
}

// A stored post is not read again: it keeps its text and gets the new counts.
func TestXSearchArticleKnown(t *testing.T) {
	for name, tc := range map[string]struct {
		stored string
		err    error
		text   string
	}{
		"article":   {"Old start (likes 1, reposts 0, replies 0)", nil, "Old start (likes 3, reposts 1, replies 2)"},
		"no counts": {"odd", nil, "https://t.co/a5 [links to http://x.com/i/article/77] (likes 3, reposts 1, replies 2)"},
		"db error":  {"", errors.New("x"), "https://t.co/a5 [links to http://x.com/i/article/77] (likes 3, reposts 1, replies 2)"},
	} {
		a := newArticleTest(t, []string{linkPost("5", "bell", articleLink, "")}, nil)
		a.x.StoredText = func(_ context.Context, id string) (string, bool, error) {
			return tc.stored, id == "5" && tc.err == nil, tc.err
		}
		items, _, err := a.x.Fetch(context.Background(), a.kv, time.Now())
		if err != nil || len(items) != 1 || items[0].Text != tc.text || len(a.reqs) != 0 {
			t.Errorf("%s: %v %+v, requests %q", name, err, items, a.reqs)
		}
	}
}
