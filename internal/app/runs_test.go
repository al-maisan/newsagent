package app

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/newsagent/internal/llm"
	"github.com/al-maisan/newsagent/internal/store"
)

func TestRunRecords(t *testing.T) {
	ctx := context.Background()
	m := &fakeModel{scores: map[string]int{"A": 8, "B": 2}}
	items := []store.Item{item("1", "A"), item("2", "B")}
	a, _ := newApp(t, m, nil)
	a.Sources = []Source{{Name: "feed", Fetch: func(context.Context) ([]store.Item, func(context.Context) error, error) { return items, nil, nil }}}
	m.onScore = func() { a.RecordCall(llm.CallInfo{InputTokens: 100, OutputTokens: 20, CostUSD: 0.5}) }
	clock := now
	a.Now = func() time.Time { clock = clock.Add(time.Second); return clock }

	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	items = []store.Item{item("3", "C")}
	m.scoreErr = &llm.TransientError{Err: errors.New("overloaded")}
	if err := a.Poll(ctx); err != nil { // a busy model is no failed poll
		t.Fatal(err)
	}
	m.scoreErr = errors.New("secret detail")
	if err := a.Poll(ctx); err == nil {
		t.Fatal("want an error")
	}
	if err := a.Digest(ctx, store.Daily); err != nil {
		t.Fatal(err)
	}
	runs, err := a.Store.Runs(ctx, now)
	if err != nil || len(runs) != 4 {
		t.Fatalf("%d runs, %v", len(runs), err)
	}
	for i, want := range []store.Run{
		{Kind: "poll", Result: store.RunOK, New: 2, Scored: 2, Calls: 1, InputTokens: 100, OutputTokens: 20, CostUSD: 0.5},
		{Kind: "poll", Result: store.RunBusy, New: 1, Waiting: 1, Calls: 1, InputTokens: 100, OutputTokens: 20, CostUSD: 0.5},
		{Kind: "poll", Result: store.RunFailed, Waiting: 1, Calls: 1, InputTokens: 100, OutputTokens: 20, CostUSD: 0.5},
		{Kind: "digest", Result: store.RunOK, Waiting: 1},
	} {
		got := runs[i]
		if got.Duration <= 0 || !got.Start.After(now) {
			t.Errorf("run %d: start %v, duration %v", i, got.Start, got.Duration)
		}
		got.Start, got.Duration = time.Time{}, 0
		if got != want {
			t.Errorf("run %d:\ngot  %+v\nwant %+v", i, got, want)
		}
	}
	out, err := a.Stats(ctx, 1, nil, nil)
	if got := strings.Join(lines(out), "\n"); err != nil || !strings.Contains(got,
		"\nday polls digests model busy failed longest new scored most waiting most held back Claude calls tokens in tokens out cost estimate\n"+
			now.Format(time.DateOnly)+" 3 1 1 1 ") || !strings.HasSuffix(got, " 3 2 1 0 3 300 60 $1.50") {
		t.Fatalf("%v\n%s", err, got)
	}
}

// The held-back world items of a digest are recorded.
func TestRunRecordsHeld(t *testing.T) {
	ctx := context.Background()
	m := &fakeModel{scores: map[string]int{"W": 8, "B": 8}}
	a, _ := newApp(t, m, nil)
	a.BRICS, a.World, a.BRICSShare = map[string]bool{"tass": true}, map[string]bool{"bbc": true}, 70
	b, w := item("1", "B"), item("2", "W")
	b.Source, w.Source = "tass", "bbc"
	if _, err := a.Store.Insert(ctx, []store.Item{b, w}, now); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.SaveScores(ctx, nil, []store.Score{{ID: 1, Score: 8}, {ID: 2, Score: 8}}); err != nil {
		t.Fatal(err)
	}
	if err := a.Digest(ctx, store.Hourly); err != nil {
		t.Fatal(err)
	}
	if runs, err := a.Store.Runs(ctx, now.Add(-time.Hour)); err != nil || len(runs) != 1 || runs[0].Kind != "hourly" || runs[0].Held != 1 {
		t.Fatalf("%+v %v", runs, err)
	}
}

func TestRunRecordFailureIsHarmless(t *testing.T) {
	ctx := context.Background()
	a, _ := newApp(t, &fakeModel{scores: map[string]int{"A": 2}}, []store.Item{item("1", "A")})
	path := filepath.Join(t.TempDir(), "r.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a.Store = st
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DROP TABLE runs`); err != nil {
		t.Fatal(err)
	}
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err := st.Get(ctx, kvLastPoll); err != nil || v == "" {
		t.Fatalf("last poll %q, %v", v, err)
	}
}

// Days follow the timezone; waiting and held-back items are not added up.
func TestWriteDays(t *testing.T) {
	at := time.Date(2026, 11, 23, 22, 30, 0, 0, time.UTC)
	var b strings.Builder
	err := writeDays(&b, []store.Run{
		{Kind: "poll", Start: at, Duration: 90 * time.Second, Result: store.RunOK, New: 5, Scored: 4, Waiting: 7, Calls: 1, InputTokens: 10, OutputTokens: 1, CostUSD: 0.125},
		{Kind: "poll", Start: at.Add(time.Hour), Duration: time.Second, Result: store.RunOK, Waiting: 3},
		{Kind: "hourly", Start: at.Add(2 * time.Hour), Duration: 2 * time.Second, Result: store.RunFailed, Waiting: 4, Held: 2},
	}, time.FixedZone("", 3600))
	want := "2026-11-23 1 0 0 0 1m30s 5 4 7 0 1 10 1 $0.12\n2026-11-24 1 1 0 1 2s 0 0 4 2 0 0 0 $0.00"
	if _, got, _ := strings.Cut(strings.Join(lines(b.String()), "\n"), "\n"); err != nil || got != want {
		t.Fatalf("%v\ngot:\n%s\nwant:\n%s", err, got, want)
	}
}
