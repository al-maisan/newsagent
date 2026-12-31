package app

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/newsagent/internal/store"
)

// lines returns the output's lines with runs of spaces made one.
func lines(s string) []string {
	return strings.Split(strings.TrimSpace(regexp.MustCompile(` +`).ReplaceAllString(s, " ")), "\n")
}

func TestStats(t *testing.T) {
	ctx := context.Background()
	a, _ := newApp(t, &fakeModel{}, nil)
	add := func(at time.Time, items ...store.Item) {
		t.Helper()
		if _, err := a.Store.Insert(ctx, items, at); err != nil {
			t.Fatal(err)
		}
	}
	it := func(src, id, author string) store.Item {
		return store.Item{Source: src, ExtID: id, Title: id, URL: "https://e.com/" + src + id, Author: author, Published: now.Add(-2 * time.Hour)}
	}
	old := it("hn", "old", "")
	old.Published = time.Time{} // undated items stay longer than 30 days
	add(now.AddDate(0, 0, -31), old)
	add(now.Add(-72*time.Hour), it("hn", "late", ""))                                                       // 2: too old to be scored
	add(now, it("hn", "3", ""), it("hn", "4", ""), it("hn", "5", ""), it("hn", "6", ""), it("hn", "7", ""), // 3-7
		it("hn", "8", ""), it("hn", "9", ""), it("x", "1", "Bell"), it("x", "2", "bell")) // 8-11
	dup := it("feed", "1", "") // 12: the same link as item 3
	dup.URL = "https://e.com/hn3"
	add(now, dup)
	if err := a.Store.SaveScores(ctx, nil, []store.Score{{ID: 3, Score: 3}, {ID: 4, Score: 4}, {ID: 5, Score: 8}, {ID: 6, Score: 9}, {ID: 7, Score: store.ScoreFiltered}}); err != nil {
		t.Fatal(err)
	}
	for range store.MaxScoreAttempts {
		if err := a.Store.SaveScores(ctx, []int64{8}, nil); err != nil {
			t.Fatal(err)
		}
	}
	// 5 shown, 6 left out as a repeat; 6 pinged, 5's ping refused.
	if err := a.Store.MarkDigest(ctx, store.Hourly, []int64{5}, []int64{6}, now); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.MarkUrgentSent(ctx, 6, now); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.MarkUrgentRejected(ctx, 5, now); err != nil {
		t.Fatal(err)
	}
	for i, vote := range []int{1, -1, -1} {
		id := int64(4 + i)
		if err := a.Store.RecordMessage(ctx, store.Sent{MessageID: id, Items: []int64{id}}, now); err != nil {
			t.Fatal(err)
		}
		if _, _, err := a.Store.ApplyVotes(ctx, []store.Vote{{MessageID: id, Value: vote, At: now}}, 3); err != nil {
			t.Fatal(err)
		}
	}

	out, err := a.Stats(ctx, 30, []string{"hn", "x", "feed", "silent"}, []string{"Bell", "zoe", "Al"})
	if err != nil {
		t.Fatal(err)
	}
	when := now.Add(-2 * time.Hour).Format("2006-01-02 15:04")
	want := []string{
		"Items fetched in the last 30 days. Scores: percent of the scored items.",
		"",
		"source items score 0-3 score 4-5 score 6-8 score 9-10 filtered merged given up waiting in digests pings liked disliked newest",
		"hn 8 25% 25% 25% 25% 1 0 2 1 1 1 1 2 " + when,
		"x 2 - - - - 0 0 0 2 0 0 0 0 " + when,
		"feed 1 - - - - 0 1 0 0 0 0 0 0 " + when,
		"silent 0 - - - - 0 0 0 0 0 0 0 0 -",
		"",
		"X account posts newest",
		"Al 0 -",
		"zoe 0 -",
		"Bell 2 " + when,
	}
	if got := lines(out); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// A shorter time leaves out the item fetched 3 days ago.
	if out, err = a.Stats(ctx, 1, nil, nil); err != nil || !strings.Contains(strings.Join(lines(out), "\n"), "\nhn 7 ") || strings.Contains(out, "X account") {
		t.Fatalf("one day: %v\n%s", err, out)
	}
}

// Thresholds at the ends of the scale, or in the wrong order, count no item twice.
func TestStatsBands(t *testing.T) {
	ctx := context.Background()
	a, _ := newApp(t, &fakeModel{}, nil)
	var items []store.Item
	var scores []store.Score
	for i := range 11 {
		items = append(items, item(string(rune('a'+i)), "t"))
		scores = append(scores, store.Score{ID: int64(i + 1), Score: i})
	}
	if _, err := a.Store.Insert(ctx, items, now); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.SaveScores(ctx, nil, scores); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		digest, urgent int
		head, row      string
	}{
		{0, 0, "none none none score 0-10", "0% 0% 0% 100%"},
		{1, 10, "none score 0 score 1-9 score 10", "0% 9% 82% 9%"},
		{6, 5, "score 0-3 score 4-5 none score 6-10", "36% 18% 0% 45%"},
	} {
		a.DigestScore, a.UrgentScore = tc.digest, tc.urgent
		out, err := a.Stats(ctx, 30, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if l := lines(out); !strings.HasPrefix(l[2], "source items "+tc.head+" filtered") || !strings.HasPrefix(l[3], "feed 11 "+tc.row+" 0 ") {
			t.Errorf("digest %d, urgent %d:\n%s", tc.digest, tc.urgent, strings.Join(l, "\n"))
		}
	}
}

func TestStatsEmpty(t *testing.T) {
	a, _ := newApp(t, &fakeModel{}, nil)
	out, err := a.Stats(context.Background(), 30, []string{"hn"}, []string{"Bell"})
	if l := strings.Join(lines(out), "\n"); err != nil || !strings.Contains(l, "\nhn 0 - - - - ") || !strings.HasSuffix(l, "\nBell 0 -") {
		t.Fatalf("%v\n%s", err, l)
	}
}
