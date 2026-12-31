package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/newsagent/internal/llm"
	"github.com/al-maisan/newsagent/internal/store"
)

type fixtureItem struct {
	ID         int64  `json:"id"`
	Source     string `json:"source"`
	Title      string `json:"title"`
	URL        string `json:"url"`
	Text       string `json:"text"`
	Score      int    `json:"score"`
	Duplicate  bool   `json:"duplicate"`
	Steering   bool   `json:"steering"`
	UrgentSent bool   `json:"urgent_sent"`
	DigestSent bool   `json:"digest_sent"`
	Vote       int    `json:"vote"`
}

func loadFixture(t *testing.T) []store.EvalItem {
	t.Helper()
	raw, err := os.ReadFile("testdata/fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	var fi []fixtureItem
	if err := json.Unmarshal(raw, &fi); err != nil {
		t.Fatal(err)
	}
	out := make([]store.EvalItem, len(fi))
	for i, f := range fi {
		out[i] = store.EvalItem{
			Item:      store.Item{ID: f.ID, Source: f.Source, Title: f.Title, URL: f.URL, Text: f.Text, Score: f.Score},
			Duplicate: f.Duplicate, Steering: f.Steering, UrgentSent: f.UrgentSent, DigestSent: f.DigestSent, Vote: f.Vote,
		}
	}
	return out
}

type fakeModel struct {
	scores      map[int64]store.Score
	scoreCalls  int
	digestCalls int
	scoreIDs    [][]int64
	digestIDs   []int64
	reported    []string
	sent        []string
	scoredItems []store.Item
}

func (f *fakeModel) Score(_ context.Context, items []store.Item, reported []string) ([]store.Score, error) {
	f.scoreCalls++
	var ids []int64
	var out []store.Score
	for _, it := range items {
		ids = append(ids, it.ID)
		out = append(out, f.scores[it.ID])
	}
	f.scoreIDs = append(f.scoreIDs, ids)
	f.reported = reported
	f.scoredItems = append(f.scoredItems, items...)
	return out, nil
}

func (f *fakeModel) Digest(_ context.Context, items []store.Item, sent []string) ([]llm.Section, []int64, error) {
	f.digestCalls++
	for _, it := range items {
		f.digestIDs = append(f.digestIDs, it.ID)
	}
	f.sent = sent
	return []llm.Section{{Heading: "Security", Entries: []llm.Entry{
		{Text: "Flaw patched", ItemIDs: []int64{1, 3}},
		{Text: "More", ItemIDs: []int64{5}},
	}}}, []int64{9}, nil
}

func TestRunFixture(t *testing.T) {
	m := &fakeModel{scores: map[int64]store.Score{
		1: {ID: 1, Score: 9},
		2: {ID: 2, Score: 2},
		3: {ID: 3, Score: 7},
		4: {ID: 4, Score: 8, Duplicate: true},
		5: {ID: 5, Score: 9},
		6: {ID: 6, Score: 8},
	}}
	u := &Usage{InputTokens: 100, OutputTokens: 20, CostUSD: 0.01}
	rep, err := Run(context.Background(), m, loadFixture(t), Options{
		Batch: 25, UrgentScore: 9, DigestScore: 6, Usage: u,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Items != 6 || rep.Scored != 6 || rep.ScoreCalls != 2 || rep.DigestCalls != 1 {
		t.Fatalf("counts: %+v", rep)
	}
	if len(m.scoreIDs) != 2 || len(m.scoreIDs[0]) != 4 || len(m.scoreIDs[1]) != 2 {
		t.Fatalf("score batches did not separate X posts: %v", m.scoreIDs)
	}
	if rep.FeedbackVotes != 3 || rep.Liked != 2 || rep.Disliked != 1 {
		t.Fatalf("feedback counts: %+v", rep)
	}
	if rep.OldAgree != 2.0/3 || rep.NewAgree != 1 {
		t.Fatalf("agreement old=%v new=%v", rep.OldAgree, rep.NewAgree)
	}
	if rep.OldLikedAvg != 7 || rep.NewLikedAvg != 8.5 || rep.OldDislikedAvg != 3 || rep.NewDislikedAvg != 2 {
		t.Fatalf("averages: %+v", rep)
	}
	if rep.OldPings != 1 || rep.NewPings != 2 || rep.BothPings != 1 || rep.StoredPings != 1 {
		t.Fatalf("pings: %+v", rep)
	}
	if rep.OldDigest != 4 || rep.NewDigest != 5 || rep.BothDigest != 4 || rep.StoredDigest != 3 {
		t.Fatalf("digest overlap: %+v", rep)
	}
	if rep.OldDuplicates != 2 || rep.NewDuplicates != 1 || rep.DupMissed != 1 || rep.DupNew != 0 {
		t.Fatalf("duplicates: %+v", rep)
	}
	if !rep.DigestRan || rep.DigestCandidates != 5 || rep.DigestShown != 3 || rep.DigestOverlap != 2 || rep.DigestSkipped != 1 {
		t.Fatalf("digest rerun: %+v", rep)
	}
	if fmt.Sprint(m.digestIDs) != "[1 5 4 6 3]" {
		t.Fatalf("digest candidate order: %v", m.digestIDs)
	}
	if rep.Usage.InputTokens != 100 || rep.Usage.OutputTokens != 20 || rep.Usage.CostUSD != 0.01 {
		t.Fatalf("usage: %+v", rep.Usage)
	}
	out := rep.String()
	for _, want := range []string{"eval: 6 items, 6 scored", "claude calls: 3", "feedback: 2 liked, 1 disliked", "pings: stored 1", "duplicates: stored 2", "digest rerun: 5 candidates", "overlap with stored digest items 2/3", "cost estimate $0.0100"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
}

func TestRunReplayContextAndAge(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	published := now.Add(-11*24*time.Hour - 3*time.Hour)
	items := []store.EvalItem{{
		Item:      store.Item{ID: 1, Source: "hn", Title: "Old story", URL: "https://e/1", Published: published},
		FetchedAt: published.Add(3 * time.Hour),
	}}
	m := &fakeModel{scores: map[int64]store.Score{1: {ID: 1, Score: 7}}}
	rep, err := Run(context.Background(), m, items, Options{
		UrgentScore: 9, DigestScore: 6, Now: now,
		Reported: []string{"Old story", "pinged"}, Sent: []string{"Old story", "digested"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.DigestRan {
		t.Fatalf("digest did not run: %+v", rep)
	}
	if len(m.scoredItems) != 1 || now.Sub(m.scoredItems[0].Published) != 3*time.Hour {
		t.Fatalf("replayed published time: %v (want age 3h)", m.scoredItems)
	}
	if fmt.Sprint(m.reported) != "[pinged]" || fmt.Sprint(m.sent) != "[digested]" {
		t.Fatalf("context: reported=%v sent=%v", m.reported, m.sent)
	}
}

func TestDigestCandidatesMatchPending(t *testing.T) {
	items := []store.EvalItem{
		{Item: store.Item{ID: 1, Source: "x", Title: "Priority low", URL: "https://e/1", Priority: store.PriorityDigest}},
		{Item: store.Item{ID: 2, Source: "hn", Title: "High duplicate", URL: "https://e/2"}, Duplicate: true},
		{Item: store.Item{ID: 3, Source: "hn", Title: "High steering", URL: "https://e/3"}, Steering: true},
		{Item: store.Item{ID: 4, Source: "hn", Title: "Low", URL: "https://e/4"}},
		{Item: store.Item{ID: 5, Source: "hn", Title: "Medium", URL: "https://e/5"}},
	}
	m := &fakeModel{scores: map[int64]store.Score{
		1: {ID: 1, Score: 1},
		2: {ID: 2, Score: 9, Duplicate: true},
		3: {ID: 3, Score: 8, Steering: true},
		4: {ID: 4, Score: 5},
		5: {ID: 5, Score: 7},
	}}
	rep, err := Run(context.Background(), m, items, Options{UrgentScore: 9, DigestScore: 6})
	if err != nil {
		t.Fatal(err)
	}
	if rep.DigestCandidates != 4 || fmt.Sprint(m.digestIDs) != "[1 2 3 5]" {
		t.Fatalf("candidates %d order %v", rep.DigestCandidates, m.digestIDs)
	}
}

func TestRunNoFeedbackNoDigest(t *testing.T) {
	m := &fakeModel{scores: map[int64]store.Score{1: {ID: 1, Score: 2}}}
	rep, err := Run(context.Background(), m, []store.EvalItem{{Item: store.Item{ID: 1, Score: 2}}}, Options{UrgentScore: 9, DigestScore: 6})
	if err != nil {
		t.Fatal(err)
	}
	if rep.FeedbackVotes != 0 || rep.DigestRan || rep.DigestCalls != 0 {
		t.Fatalf("report: %+v", rep)
	}
	if out := rep.String(); !strings.Contains(out, "feedback: no votes") || !strings.Contains(out, "digest rerun: not run") {
		t.Fatalf("report text:\n%s", out)
	}
}

func TestDigestCandidateAlwaysMin(t *testing.T) {
	post := store.Item{Priority: store.PriorityDigest}
	mention := store.Item{Priority: store.PriorityDigest, Mention: true}
	for _, tc := range []struct {
		it               store.Item
		score, alwaysMin int
		want             bool
	}{
		{post, 0, 0, true}, {post, 2, 3, false}, {post, 3, 3, true}, {mention, 0, 3, true}, {store.Item{}, 5, 3, false}, {store.Item{}, 6, 3, true},
	} {
		if got := digestCandidate(tc.it, tc.score, 6, tc.alwaysMin); got != tc.want {
			t.Errorf("%+v", tc)
		}
	}
}
