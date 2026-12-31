package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/al-maisan/newsagent/internal/store"
)

const reader = 5

func getenv(k string) string {
	return map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "k", "TELEGRAM_BOT_TOKEN": "secret-token"}[k]
}

// setup writes a config with telegram.feedback set to fb and returns its
// path and the database path.
func setup(t *testing.T, fb bool) (cfg, db string) {
	t.Helper()
	dir := t.TempDir()
	db = filepath.Join(dir, "n.db")
	c := fmt.Sprintf(`{"db_path":%q,"llm":{"interests":"tech"},"telegram":{"chat_id":"%d","feedback":%t}}`, db, reader, fb)
	cfg = filepath.Join(dir, "c.json")
	if err := os.WriteFile(cfg, []byte(c), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg, db
}

func TestFeedbackOff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("Telegram called: %s", r.URL.Path)
	}))
	defer srv.Close()
	cfg, db := setup(t, false)
	if err := run([]string{"-config", cfg, "feedback"}, getenv, srv.URL, srv.Client()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("database opened: %v", err)
	}
}

// The feedback command reads and applies votes, confirms them, and does
// nothing else.
func TestFeedbackOn(t *testing.T) {
	cfg, db := setup(t, true)
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := st.Insert(context.Background(), []store.Item{{Source: "hn", ExtID: "1", Title: "Huge", URL: "https://e.com/1"}}, now); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordMessage(context.Background(), store.Sent{MessageID: 10, Items: []int64{1}}, now); err != nil {
		t.Fatal(err)
	}
	st.Close()
	var mu sync.Mutex
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Offset int64 `json:"offset"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		calls = append(calls, fmt.Sprintf("%s %d", strings.TrimPrefix(r.URL.Path, "/botsecret-token/"), req.Offset))
		mu.Unlock()
		res := "[]"
		if req.Offset == 0 {
			res = fmt.Sprintf(`[{"update_id":7,"message_reaction":{"chat":{"id":%d,"type":"private"},"message_id":10,
				"user":{"id":%d},"date":%d,"new_reaction":[{"type":"emoji","emoji":"👍"}]}}]`, reader, reader, now.Unix())
		}
		fmt.Fprintf(w, `{"ok":true,"result":%s}`, res)
	}))
	defer srv.Close()
	if err := run([]string{"-config", cfg, "feedback"}, getenv, srv.URL, srv.Client()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(calls) != "[getUpdates 0 getUpdates 8]" {
		t.Fatalf("calls %q", calls)
	}
	st, err = store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if liked, _, err := st.Feedback(context.Background(), 10); err != nil || fmt.Sprint(liked) != "[Huge]" {
		t.Fatalf("liked=%q err=%v", liked, err)
	}
}

func TestUsage(t *testing.T) {
	cfg, _ := setup(t, true)
	for _, args := range [][]string{{"-config", cfg}, {"-config", cfg, "votes"}, {"-config", cfg, "poll", "feedback"}} {
		if err := run(args, getenv, "http://127.0.0.1:1", nil); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("%q: err=%v", args, err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHeartbeatRedactsURL(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}
	if err := heartbeat(context.Background(), client, "https://hc.example/ping/secret-token"); err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("heartbeat error leaked URL token: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	if err := heartbeat(context.Background(), srv.Client(), srv.URL+"/secret-token"); err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("heartbeat status error leaked URL token: %v", err)
	}
}

func TestBackupCommand(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "n.db")
	backups := filepath.Join(dir, "backups")
	cfg := filepath.Join(dir, "c.json")
	c := fmt.Sprintf(`{"db_path":%q,"backup_dir":%q,"llm":{"interests":"tech"},"telegram":{"chat_id":"%d"}}`, db, backups, reader)
	if err := os.WriteFile(cfg, []byte(c), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := st.Insert(context.Background(), []store.Item{{Source: "hn", ExtID: "1", Title: "Backed up", URL: "https://e.com/1"}}, now); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if err := run([]string{"-config", cfg, "backup"}, getenv, "http://127.0.0.1:1", nil); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(backups)
	if err != nil || len(entries) != 1 {
		t.Fatalf("backups: %v %v", entries, err)
	}
	b, err := store.Open(filepath.Join(backups, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	un, err := b.Unscored(context.Background(), now.Add(-time.Hour), 10)
	if err != nil || len(un) != 1 || un[0].Title != "Backed up" {
		t.Fatalf("backup contents: %v %+v", err, un)
	}
}

func TestEvalCommand(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "n.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := st.Insert(context.Background(), []store.Item{
		{Source: "hn", ExtID: "1", Title: "Important", URL: "https://e.com/1"},
		{Source: "hn", ExtID: "2", Title: "Minor", URL: "https://e.com/2"},
	}, now); err != nil {
		t.Fatal(err)
	}
	un, _ := st.Unscored(context.Background(), now.Add(-time.Hour), 10)
	if err := st.SaveScores(context.Background(), []int64{un[0].ID, un[1].ID}, []store.Score{
		{ID: un[0].ID, Score: 9}, {ID: un[1].ID, Score: 3},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordMessage(context.Background(), store.Sent{MessageID: 10, Items: []int64{un[0].ID}}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ApplyVotes(context.Background(), []store.Vote{{MessageID: 10, Value: 1, At: now}}, 10); err != nil {
		t.Fatal(err)
	}
	st.Close()
	scoreOut := `{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"items":[{"id":1,"score":8,"summary":"s","duplicate":false,"steering":false},{"id":2,"score":3,"summary":"s","duplicate":false,"steering":false}]},"usage":{"input_tokens":100,"output_tokens":20},"total_cost_usd":0.005}`
	digestOut := `{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"sections":[{"heading":"Tech","entries":[{"text":"Line","item_ids":[1]}]}],"skipped_ids":[]},"usage":{"input_tokens":50,"output_tokens":10},"total_cost_usd":0.002}`
	if err := os.WriteFile(filepath.Join(dir, "score"), []byte(scoreOut), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "digest"), []byte(digestOut), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nd=" + dir + "\ncat > \"$d/stdin\"\nif grep -q '\"already_sent\"' \"$d/stdin\"; then cp \"$d/stdin\" \"$d/digest-in\"; cat \"$d/digest\"; else cp \"$d/stdin\" \"$d/score-in\"; cat \"$d/score\"; fi\n"
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "c.json")
	c := fmt.Sprintf(`{"db_path":%q,"llm":{"claude_path":%q,"home_dir":%q,"interests":"tech"},"telegram":{"chat_id":"%d","feedback":true}}`, db, bin, dir, reader)
	if err := os.WriteFile(cfg, []byte(c), 0o600); err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := run([]string{"-config", cfg, "eval"}, getenv, "http://127.0.0.1:1", nil)
	w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	r.Close()
	if runErr != nil {
		t.Fatal(runErr)
	}
	for _, want := range []string{"eval: 2 items, 2 scored", "claude calls: 2", "cost estimate $0.0070", "digest rerun: 1 candidates"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("eval output lacks %q:\n%s", want, out)
		}
	}
	scoreIn, err := os.ReadFile(filepath.Join(dir, "score-in"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(scoreIn), `"reader_feedback"`) {
		t.Fatalf("eval leaked reader feedback into scoring:\n%s", scoreIn)
	}
	digestIn, err := os.ReadFile(filepath.Join(dir, "digest-in"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(digestIn), `"already_sent":[]`) || !strings.Contains(string(scoreIn), `"already_reported":[]`) {
		t.Fatalf("eval passed evaluated item titles as repeat context:\nscore: %s\ndigest: %s", scoreIn, digestIn)
	}
}

// check validates the config and secrets and does nothing else.
func TestCheck(t *testing.T) {
	cfg, db := setup(t, true)
	if err := run([]string{"-config", cfg, "check"}, getenv, "http://127.0.0.1:1", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("database opened: %v", err)
	}
	if err := run([]string{"-config", cfg, "check"}, func(string) string { return "" }, "http://127.0.0.1:1", nil); err == nil || !strings.Contains(err.Error(), "TELEGRAM_BOT_TOKEN") {
		t.Errorf("missing secrets: err=%v", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{"feeds":[{"name":"a","url":"https://a"} {"name":"b"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"-config", bad, "check"}, getenv, "http://127.0.0.1:1", nil); err == nil || !strings.Contains(err.Error(), "parse config") {
		t.Errorf("broken JSON: err=%v", err)
	}
}

func TestPruneBackups(t *testing.T) {
	const newest = "newsagent-backup-20261201-000000.db" // the clock went back: not the last by name
	files := []string{
		"newsagent-backup-20261205-033000.db", newest, "newsagent-backup-20261203-033000-17.db", "newsagent-backup-20261204-033000.db",
		"newsagent-backup-20261101-033000.db.gz", "my-newsagent-backup-20261101-033000.db", "newsagent.db", "notes.txt",
	}
	for _, tc := range []struct {
		keep int
		gone []string
	}{
		{0, nil},
		{4, nil},
		{3, []string{"newsagent-backup-20261203-033000-17.db"}},
		{1, []string{"newsagent-backup-20261203-033000-17.db", "newsagent-backup-20261204-033000.db", "newsagent-backup-20261205-033000.db"}},
	} {
		dir := t.TempDir()
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Mkdir(filepath.Join(dir, "newsagent-backup-20260101-000000.db"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := pruneBackups(dir, newest, tc.keep); err != nil {
			t.Fatal(err)
		}
		var gone []string
		for _, f := range files {
			if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
				gone = append(gone, f)
			}
		}
		slices.Sort(gone)
		if _, err := os.Stat(filepath.Join(dir, "newsagent-backup-20260101-000000.db")); err != nil || !slices.Equal(gone, tc.gone) {
			t.Errorf("keep %d: deleted %q, want %q (directory: %v)", tc.keep, gone, tc.gone, err)
		}
	}
}

// stats prints the configured sources and accounts, also with an empty
// database, and sends nothing.
func TestStatsCommand(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.json")
	c := fmt.Sprintf(`{"db_path":%q,"hn":{"enabled":true},"feeds":[{"name":"lwn","url":"https://lwn.net/rss"}],
		"xsearch":{"enabled":true,"accounts":["Bell"]},"llm":{"interests":"tech"},"telegram":{"chat_id":"%d"}}`, filepath.Join(dir, "n.db"), reader)
	if err := os.WriteFile(cfg, []byte(c), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(k string) string {
		if k == "SOCIALDATA_API_KEY" {
			return "k"
		}
		return getenv(k)
	}
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := run([]string{"-config", cfg, "-days", "7", "stats"}, env, "http://127.0.0.1:1", nil)
	w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	r.Close()
	if runErr != nil {
		t.Fatal(runErr)
	}
	for _, want := range []string{"last 7 days", "\nhn ", "\nx ", "\nlwn ", "\nBell "} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, days := range []string{"0", "31"} {
		if err := run([]string{"-config", cfg, "-days", days, "stats"}, env, "http://127.0.0.1:1", nil); err == nil || !strings.Contains(err.Error(), "-days") {
			t.Errorf("-days %s: %v", days, err)
		}
	}
}

// A poll records its Claude calls and their cost.
func TestPollRecordsCalls(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "n.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := st.Insert(ctx, []store.Item{{Source: "hn", ExtID: "1", Title: "One", URL: "https://e.com/1"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "claude")
	script := "#!/bin/sh\ncat > /dev/null\n" + `echo '{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"items":[{"id":1,"score":3,"summary":"s","duplicate":false,"steering":false}]},"usage":{"input_tokens":100,"output_tokens":20},"total_cost_usd":0.005}'` + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "c.json")
	c := fmt.Sprintf(`{"db_path":%q,"hn":{"enabled":false},"llm":{"claude_path":%q,"home_dir":%q,"interests":"tech"},"telegram":{"chat_id":"%d"}}`, db, bin, dir, reader)
	if err := os.WriteFile(cfg, []byte(c), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"-config", cfg, "poll"}, getenv, "http://127.0.0.1:1", nil); err != nil {
		t.Fatal(err)
	}
	runs, err := st.Runs(ctx, time.Unix(0, 0))
	if err != nil || len(runs) != 1 || runs[0].Scored != 1 || runs[0].Calls != 1 || runs[0].InputTokens != 100 || runs[0].OutputTokens != 20 || runs[0].CostUSD != 0.005 {
		t.Fatalf("%+v %v", runs, err)
	}
}
