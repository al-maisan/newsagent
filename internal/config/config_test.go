package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/newsagent/internal/store"
)

func write(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

var baseEnv = map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "k", "TELEGRAM_BOT_TOKEN": "t"}

var xEnv = map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "k", "TELEGRAM_BOT_TOKEN": "t",
	"X_CONSUMER_KEY": "a", "X_CONSUMER_SECRET": "b", "X_ACCESS_TOKEN": "c", "X_ACCESS_TOKEN_SECRET": "d"}

func TestLoadDefaults(t *testing.T) {
	p := write(t, `{"llm":{"interests":"tech"},"telegram":{"chat_id":"1"},"hn":{"enabled":true},
		"feeds":[{"name":"lwn","url":"https://lwn.net/headlines/rss"}]}`)
	c, err := Load(p, env(baseEnv))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Digest.EachItemOnce {
		t.Fatal("digest.each_item_once must default to true")
	}
	if c2, err := Load(write(t, `{"digest":{"each_item_once":false},"llm":{"interests":"tech"},"telegram":{"chat_id":"1"}}`), env(baseEnv)); err != nil || c2.Digest.EachItemOnce {
		t.Fatalf("each_item_once false: %v %+v", err, c2)
	}
	if c.LLM.ScoreBatch != 25 || len(c.Filter.Drop) != 0 {
		t.Fatalf("score_batch/filter defaults: %+v", c.LLM)
	}
	if c4, err := Load(write(t, `{"filter":{"drop":["giveaway","promo code"]},"llm":{"interests":"tech","score_batch":5},"telegram":{"chat_id":"1"}}`), env(baseEnv)); err != nil || c4.LLM.ScoreBatch != 5 || len(c4.Filter.Drop) != 2 {
		t.Fatalf("score_batch/filter: %v %+v", err, c4)
	}
	if c3, err := Load(write(t, `{"thresholds":{"max_ping_age":"6h"},"llm":{"interests":"tech"},"telegram":{"chat_id":"1"}}`), env(baseEnv)); err != nil || time.Duration(c3.Thresholds.MaxPingAge) != 6*time.Hour {
		t.Fatalf("max_ping_age 6h: %v %+v", err, c3)
	}
	if c.LLM.Model != "claude-opus-5-5" || c.HN.TopN != 30 || time.Duration(c.MaxAge) != 48*time.Hour || c.Thresholds.Urgent != 9 ||
		time.Duration(c.Thresholds.MaxPingAge) != 12*time.Hour || c.BackupDir != "/var/lib/newsagent/backups" ||
		time.Duration(c.Alarms.PollAfter) != time.Hour || time.Duration(c.Alarms.DigestAfter) != 26*time.Hour || c.Alarms.SourceFailures != 3 || time.Duration(c.Alarms.QuietAfter) != 72*time.Hour {
		t.Fatalf("defaults not applied: %+v", c)
	}
	c5, err := Load(write(t, `{"db_path":"rel/data/news.db","llm":{"interests":"tech"},"telegram":{"chat_id":"1"}}`), env(baseEnv))
	if err != nil {
		t.Fatalf("relative db_path: %v", err)
	}
	abs, _ := filepath.Abs("rel/data/news.db")
	if want := store.BackupDir(abs); c5.BackupDir != want {
		t.Fatalf("relative db_path backup_dir=%q, want %q", c5.BackupDir, want)
	}
}

func TestLoadErrors(t *testing.T) {
	cases := map[string]string{
		"unknown field":    `{"bogus":1,"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"x secrets":        `{"x":{"enabled":true},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"feed scheme":      `{"feeds":[{"name":"a","url":"file:///etc/passwd"}],"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"duplicate feed":   `{"feeds":[{"name":"hn","url":"https://a"}],"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"bad effort":       `{"llm":{"interests":"x","score_effort":"huge"},"telegram":{"chat_id":"1"}}`,
		"no chat":          `{"llm":{"interests":"x"}}`,
		"chat template":    `{"llm":{"interests":"x"},"telegram":{"chat_id":"REPLACE_WITH_CHAT_ID"}}`,
		"bad duration":     `{"max_age":"soon","llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"max_age long":     `{"max_age":"720h","llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"bad timezone":     `{"timezone":"Mars/Base","llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"max_ping_age 0":   `{"thresholds":{"max_ping_age":"0s"},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"max_ping_age <0":  `{"thresholds":{"max_ping_age":"-1h"},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"score_batch":      `{"llm":{"interests":"x","score_batch":51},"telegram":{"chat_id":"1"}}`,
		"drop short":       `{"filter":{"drop":["a"]},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"drop space":       `{"filter":{"drop":[" ad "]},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"drop no word":     `{"filter":{"drop":["--"]},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"drop twice":       `{"filter":{"drop":["Promo code","promo  CODE"]},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"drop control":     `{"filter":{"drop":["a\u0000b"]},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"drop too many":    `{"filter":{"drop":[` + strings.Repeat(`"ab",`, maxDrop) + `"cd"]},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"backup outside":   `{"db_path":"/var/lib/newsagent/newsagent.db","backup_dir":"/var/backups/newsagent","llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"backup relative":  `{"db_path":"/var/lib/newsagent/newsagent.db","backup_dir":"backups","llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"poll_after <0":    `{"alarms":{"poll_after":"-1h"},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"digest_after <0":  `{"alarms":{"digest_after":"-1h"},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"source_failures":  `{"alarms":{"source_failures":-1},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"heartbeat scheme": `{"alarms":{"heartbeat_url":"ftp://example.com/hb"},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"heartbeat host":   `{"alarms":{"heartbeat_url":"https:///hb"},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
	}
	for name, cfg := range cases {
		if _, err := Load(write(t, cfg), env(baseEnv)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	_, err := Load(write(t, `{"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`), env(nil))
	if err == nil || !strings.Contains(err.Error(), "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Errorf("missing secrets: got %v", err)
	}
}

func TestLoadX(t *testing.T) {
	cases := map[string]string{
		`{"x":{"enabled":true,"accounts":["@esr"]}`:              "not a valid username",
		`{"x":{"enabled":true,"home_timeline":false}`:            "all off",
		`{"x":{"enabled":true,"accounts":["hdmoore","HDMoore"]}`: "listed twice",
		`{"x":{"enabled":true,"accounts":["esr","a_b1"]}`:        "",
	}
	for prefix, want := range cases {
		_, err := Load(write(t, prefix+`,"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`), env(xEnv))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: got %v, want %q", prefix, err, want)
		}
	}
}

func TestLoadNeverPing(t *testing.T) {
	cases := map[string]string{
		`["hn","x","lwn"]`: "",
		`["lobsters"]`:     "not hn, x or a feed name",
		`["LWN"]`:          "not hn, x or a feed name",
		`["hn","hn"]`:      "listed twice",
	}
	for list, want := range cases {
		_, err := Load(write(t, `{"feeds":[{"name":"lwn","url":"https://lwn.net/headlines/rss"}],"thresholds":{"never_ping":`+list+`},
			"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`), env(baseEnv))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: got %v, want %q", list, err, want)
		}
	}
}

func TestLoadBias(t *testing.T) {
	cases := map[string]string{
		`{}`:                      "",
		`{"hn":-2,"x":2,"lwn":0}`: "",
		`{"lobsters":1}`:          "not hn, x or a feed name",
		`{"hn":3}`:                "must be -2..2",
		`{"lwn":-3}`:              "must be -2..2",
		`{"hn":1.5}`:              "parse config",
	}
	for bias, want := range cases {
		_, err := Load(write(t, `{"feeds":[{"name":"lwn","url":"https://lwn.net/headlines/rss"}],"thresholds":{"bias":`+bias+`},
			"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`), env(baseEnv))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: got %v, want %q", bias, err, want)
		}
	}
}

func TestLoadExamples(t *testing.T) {
	many := strings.TrimSuffix(strings.Repeat(`{"title":"t","score":1},`, 21), ",")
	cases := map[string]string{
		`[]`: "",
		`[{"title":"Linux 7.0 released","score":7},{"title":"Ein Kätzchen","score":0}]`: "",
		`[{"title":"` + strings.Repeat("ä", 200) + `","score":10}]`:                     "",
		`[{"title":"` + strings.Repeat("a", 201) + `","score":5}]`:                      "title must be",
		`[{"title":"  ","score":5}]`:                                                    "title must be",
		`[{"title":"a\nb","score":5}]`:                                                  "title must be",
		`[{"title":"a","score":11}]`:                                                    "score must be 0..10",
		`[{"title":"a","score":-1}]`:                                                    "score must be 0..10",
		`[{"title":"a","score":1,"why":"x"}]`:                                           "unknown field",
		`[` + many + `]`:                                                                "at most 20",
	}
	for list, want := range cases {
		c, err := Load(write(t, `{"llm":{"interests":"x","examples":`+list+`},"telegram":{"chat_id":"1"}}`), env(baseEnv))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%.40s: got %v, want %q", list, err, want)
		}
		if want == "" && err == nil && list != `[]` && len(c.LLM.Examples) == 0 {
			t.Errorf("%.40s: examples not loaded", list)
		}
	}
}

func TestLoadRescore(t *testing.T) {
	c, err := Load(write(t, `{"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`), env(baseEnv))
	if err != nil || c.Thresholds.RescoreHNPoints != 200 || c.Thresholds.RescoreXLikes != 0 {
		t.Fatalf("rescore defaults: %v %+v", err, c.Thresholds)
	}
	for th, want := range map[string]string{
		`{"rescore_hn_points":0,"rescore_x_likes":1000}`: "",
		`{"rescore_hn_points":-1}`:                       "must be >= 0",
		`{"rescore_x_likes":-5}`:                         "must be >= 0",
	} {
		_, err := Load(write(t, `{"thresholds":`+th+`,"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`), env(baseEnv))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: got %v, want %q", th, err, want)
		}
	}
}

func TestLoadAcceptsChatIDsAndDisabledHN(t *testing.T) {
	for _, cfg := range []string{
		`{"llm":{"interests":"x"},"telegram":{"chat_id":"-1001234567890"}}`,
		`{"llm":{"interests":"x"},"telegram":{"chat_id":"@my_channel"}}`,
		`{"hn":{"enabled":false,"top_n":0},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
	} {
		if _, err := Load(write(t, cfg), env(baseEnv)); err != nil {
			t.Errorf("%s: %v", cfg, err)
		}
	}
	if _, err := Load(write(t, `{"hn":{"enabled":true,"top_n":0},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`), env(baseEnv)); err == nil {
		t.Error("enabled hn with top_n 0: want error")
	}
}

// The example config must fail only on its placeholders, so a verbatim
// copy can't run with a made-up chat or follow a random X account.
func TestExampleConfigPlaceholders(t *testing.T) {
	_, err := Load("../../deploy/config.example.json", env(xEnv))
	if err == nil {
		t.Fatal("example config with placeholders must not load")
	}
	lines := strings.Split(err.Error(), "\n")
	if len(lines) != 2 || !strings.Contains(err.Error(), "REPLACE_WITH_CHAT_ID") || !strings.Contains(err.Error(), "REPLACE_OR_REMOVE") {
		t.Fatalf("want exactly the two placeholder errors, got:\n%v", err)
	}
	b, rerr := os.ReadFile("../../deploy/config.example.json")
	if rerr != nil {
		t.Fatal(rerr)
	}
	fixed := strings.NewReplacer(`"REPLACE_WITH_CHAT_ID"`, `"12345"`, `"REPLACE_OR_REMOVE"`, `"real_account"`).Replace(string(b))
	c, err := Load(write(t, fixed), env(xEnv))
	if err != nil {
		t.Fatalf("example config with placeholders filled in must load: %v", err)
	}
	for _, f := range c.Feeds {
		if h := f.PrivateHost(); h != "" {
			t.Fatalf("public example feeds must all be checked, got exempt host %q", h)
		}
	}
}

func TestPrivateHost(t *testing.T) {
	for _, tc := range []struct {
		f    Feed
		want string
	}{
		{Feed{URL: "https://lobste.rs/rss"}, ""}, // a public feed host is never exempt
		{Feed{URL: "http://nas.lan:8080/rss", Private: true}, "nas.lan"},
		{Feed{URL: "http://192.168.1.5/rss"}, "192.168.1.5"},
		{Feed{URL: "http://[fd7a:115c::1]/rss"}, "fd7a:115c::1"},
	} {
		if got := tc.f.PrivateHost(); got != tc.want {
			t.Errorf("PrivateHost(%s) = %q, want %q", tc.f.URL, got, tc.want)
		}
	}
}

func TestLoadXSearch(t *testing.T) {
	cfg := `{"xsearch":{"enabled":true,"accounts":["alice","Bob_2"]},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`
	if _, err := Load(write(t, cfg), env(baseEnv)); err == nil || !strings.Contains(err.Error(), "SOCIALDATA_API_KEY") {
		t.Fatalf("missing key: got %v", err)
	}
	e := map[string]string{"SOCIALDATA_API_KEY": "k"}
	for k, v := range xEnv { // incl. X secrets, so "in both sources" fails only on the overlap
		e[k] = v
	}
	c, err := Load(write(t, cfg), env(e))
	if err != nil {
		t.Fatal(err)
	}
	ok := `{"xsearch":{"enabled":true,"accounts":["alice","bob"],"always_digest":["Bob"]},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`
	if _, err := Load(write(t, ok), env(e)); err != nil {
		t.Fatalf("always_digest subset: %v", err)
	}
	if c.Secrets.SocialDataKey != "k" || time.Duration(c.XSearch.MinInterval) != 15*time.Minute || c.XSearch.MaxPerDay != 2000 || c.XSearch.MaxArticles != 50 || !c.XSearch.IncludeReposts {
		t.Fatalf("defaults: %+v", c.XSearch)
	}
	for name, bad := range map[string]string{
		"no accounts":       `{"xsearch":{"enabled":true},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"bad account":       `{"xsearch":{"enabled":true,"accounts":["@alice"]},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"duplicate":         `{"xsearch":{"enabled":true,"accounts":["a","A"]},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"low cap":           `{"xsearch":{"enabled":true,"accounts":["a"],"max_posts_per_day":5},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"articles":          `{"xsearch":{"enabled":true,"accounts":["a"],"max_articles_per_day":-1},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"digest not listed": `{"xsearch":{"enabled":true,"accounts":["a"],"always_digest":["b"]},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
		"in both sources":   `{"x":{"enabled":true,"accounts":["Alice"]},"xsearch":{"enabled":true,"accounts":["alice"]},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`,
	} {
		if _, err := Load(write(t, bad), env(e)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestLoadFeedback(t *testing.T) {
	c, err := Load(write(t, `{"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`), env(baseEnv))
	if err != nil || c.Telegram.Feedback {
		t.Fatalf("feedback must be off by default: %v", err)
	}
	c, err = Load(write(t, `{"llm":{"interests":"x"},"telegram":{"chat_id":"123","feedback":true}}`), env(baseEnv))
	if id, ferr := c.FeedbackChatID(); err != nil || ferr != nil || id != 123 {
		t.Fatalf("private chat: %v %v %d", err, ferr, id)
	}
	for _, chat := range []string{"-1001234567890", "@my_channel", "0"} {
		if _, err := Load(write(t, `{"llm":{"interests":"x"},"telegram":{"chat_id":"`+chat+`","feedback":true}}`), env(baseEnv)); err == nil {
			t.Errorf("chat %s: feedback needs a private chat", chat)
		}
	}
}

func TestLoadRegions(t *testing.T) {
	feeds := func(r1, r2 string) string {
		return `[{"name":"a","url":"https://a.example/rss","region":"` + r1 + `"},{"name":"b","url":"https://b.example/rss","region":"` + r2 + `"}]`
	}
	cases := []struct{ feeds, digest, want string }{
		{feeds("brics", "world"), `{}`, ""},
		{feeds("", ""), `{}`, ""},
		{feeds("brics", ""), `{"brics_share":100}`, ""},
		{feeds("brics", "world"), `{"brics_share":1}`, ""},
		{feeds("BRICS", "world"), `{}`, "region must be"},
		{feeds("west", ""), `{}`, "region must be"},
		{feeds("world", ""), `{}`, "needs at least one"},
		{feeds("brics", "world"), `{"brics_share":0}`, "brics_share must be 1..100"},
		{feeds("brics", "world"), `{"brics_share":101}`, "brics_share must be 1..100"},
	}
	for _, tc := range cases {
		c, err := Load(write(t, `{"feeds":`+tc.feeds+`,"digest":`+tc.digest+`,"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`), env(baseEnv))
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s %s: got %v, want %q", tc.feeds, tc.digest, err, tc.want)
		}
		if err == nil && tc.digest == `{}` && c.Digest.BRICSShare != 70 {
			t.Errorf("brics_share default: got %d, want 70", c.Digest.BRICSShare)
		}
	}
}

func TestNearMissesNeedFeedback(t *testing.T) {
	for cfg, want := range map[string]bool{
		`"digest":{"near_misses":3},"telegram":{"chat_id":"1","feedback":true}`:  true,
		`"digest":{"near_misses":3},"telegram":{"chat_id":"1"}`:                  false,
		`"digest":{"near_misses":11},"telegram":{"chat_id":"1","feedback":true}`: false,
		`"digest":{"near_misses":-1},"telegram":{"chat_id":"1","feedback":true}`: false,
	} {
		if _, err := Load(write(t, `{"llm":{"interests":"x"},`+cfg+`}`), env(baseEnv)); (err == nil) != want {
			t.Errorf("%s: %v", cfg, err)
		}
	}
}

func TestQuietHours(t *testing.T) {
	at := func(s string) time.Time {
		c, err := time.Parse("15:04:05", s)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	night, noon := QuietHours{"23:00", "07:30"}, QuietHours{"12:00", "13:00"}
	for _, tc := range []struct {
		q    QuietHours
		at   string
		want bool
	}{
		{night, "22:59:59", false}, {night, "23:00:00", true}, {night, "00:00:00", true}, {night, "07:29:59", true}, {night, "07:30:00", false},
		{noon, "11:59:59", false}, {noon, "12:00:00", true}, {noon, "12:59:59", true}, {noon, "13:00:00", false}, {noon, "00:00:00", false},
		{QuietHours{}, "00:00:00", false},
	} {
		if got := tc.q.Contains(at(tc.at)); got != tc.want {
			t.Errorf("%+v at %s: %v", tc.q, tc.at, got)
		}
	}
	for q, want := range map[string]bool{
		`{"from":"23:00","to":"07:00"}`: true, `{}`: true,
		`{"from":"23:00"}`: false, `{"to":"07:00"}`: false, `{"from":"24:00","to":"07:00"}`: false,
		`{"from":"7 pm","to":"07:00"}`: false, `{"from":"07:00","to":"07:00"}`: false,
	} {
		_, err := Load(write(t, `{"thresholds":{"quiet_hours":`+q+`},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`), env(baseEnv))
		if (err == nil) != want {
			t.Errorf("%s: %v", q, err)
		}
	}
}

func TestQuietAfter(t *testing.T) {
	for v, want := range map[string]bool{"0s": true, "24h": true, "240h": true, "23h": false, "-24h": false} {
		if _, err := Load(write(t, `{"alarms":{"quiet_after":"`+v+`"},"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`), env(baseEnv)); (err == nil) != want {
			t.Errorf("%s: %v", v, err)
		}
	}
}

func TestAlwaysMinScore(t *testing.T) {
	for v, want := range map[string]bool{
		`"thresholds":{"digest":5},"digest":{"always_min_score":5}`: true,
		`"thresholds":{"digest":5},"digest":{"always_min_score":6}`: false,
		`"digest":{"always_min_score":0}`:                           true,
		`"digest":{"always_min_score":-1}`:                          false,
	} {
		if _, err := Load(write(t, `{`+v+`,"llm":{"interests":"x"},"telegram":{"chat_id":"1"}}`), env(baseEnv)); (err == nil) != want {
			t.Errorf("%s: %v", v, err)
		}
	}
}
