package eval

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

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
}

func (f *fakeModel) Score(_ context.Context, items []store.Item, _ []string) ([]store.Score, error) {
	f.scoreCalls++
	var ids []int64
	var out []store.Score
	for _, it := range items {
		ids = append(ids, it.ID)
		out = append(out, f.scores[it.ID])
	}
	f.scoreIDs = append(f.scoreIDs, ids)
	return out, nil
}

func (f *fakeModel) Digest(_ context.Context, items []store.Item, _ []string) ([]llm.Section, []int64, error) {
	f.digestCalls++
	for _, it := range items {
		f.digestIDs = append(f.digestIDs, it.ID)
	}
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
	if rep.OldDigest != 2 || rep.NewDigest != 4 || rep.BothDigest != 2 || rep.StoredDigest != 3 {
		t.Fatalf("digest overlap: %+v", rep)
	}
	if rep.OldDuplicates != 2 || rep.NewDuplicates != 1 || rep.DupMissed != 1 || rep.DupNew != 0 {
		t.Fatalf("duplicates: %+v", rep)
	}
	if !rep.DigestRan || rep.DigestCandidates != 4 || rep.DigestShown != 3 || rep.DigestOverlap != 2 || rep.DigestSkipped != 1 {
		t.Fatalf("digest rerun: %+v", rep)
	}
	if rep.Usage.InputTokens != 100 || rep.Usage.OutputTokens != 20 || rep.Usage.CostUSD != 0.01 {
		t.Fatalf("usage: %+v", rep.Usage)
	}
	out := rep.String()
	for _, want := range []string{"eval: 6 items, 6 scored", "claude calls: 3", "feedback: 2 liked, 1 disliked", "pings: stored 1", "duplicates: stored 2", "digest rerun: 4 candidates", "overlap with stored digest items 2/3", "cost estimate $0.0100"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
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
