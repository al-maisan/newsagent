package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
