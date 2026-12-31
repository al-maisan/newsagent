// Package eval replays stored items through the scoring and digest model
// and reports how the result compares with stored scores and feedback.
package eval

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/al-maisan/newsagent/internal/llm"
	"github.com/al-maisan/newsagent/internal/store"
)

// Model is what the eval harness needs from the Claude wrapper.
type Model interface {
	Score(ctx context.Context, items []store.Item, alreadyReported []string) ([]store.Score, error)
	Digest(ctx context.Context, items []store.Item, alreadySent []string) ([]llm.Section, []int64, error)
}

// Usage accumulates token and cost reports from Claude CLI calls. Pass a
// pointer in Options.Usage and set Claude.OnCall = usage.Record.
type Usage struct {
	InputTokens  int
	OutputTokens int
	CostUSD      float64
}

// Record adds one CLI call's reported usage and cost.
func (u *Usage) Record(ci llm.CallInfo) {
	if u == nil {
		return
	}
	u.InputTokens += ci.InputTokens
	u.OutputTokens += ci.OutputTokens
	u.CostUSD += ci.CostUSD
}

// Options configures one eval run.
type Options struct {
	Batch           int // items per scoring call (0: 25)
	UrgentScore     int
	DigestScore     int
	AlwaysMinScore  int // digest.always_min_score
	DigestMax       int // most digest candidates to pass to Digest (0: 80)
	DigestMaxAlways int // most priority "digest" items first (0: 30)
	Bias            map[string]int
	// Reported and Sent are the stored ping/digest titles passed to the
	// model as already_reported/already_sent, matching production context.
	Reported []string
	Sent     []string
	// Now is the reference time for replaying item ages; zero means time.Now.
	Now   time.Time
	Usage *Usage
}

// Report is the result of comparing a replay with the stored database.
type Report struct {
	Items  int
	Scored int

	ScoreCalls  int
	DigestCalls int
	ScoreTime   time.Duration
	DigestTime  time.Duration
	Usage       Usage

	FeedbackVotes  int
	Liked          int
	Disliked       int
	NearLiked      int // of Liked: shown as near misses
	NearDisliked   int
	OldAgree       float64
	NewAgree       float64
	OldLikedAvg    float64
	NewLikedAvg    float64
	OldDislikedAvg float64
	NewDislikedAvg float64

	StoredPings   int
	StoredDigest  int
	OldPings      int
	NewPings      int
	BothPings     int
	OldDigest     int
	NewDigest     int
	BothDigest    int
	OldDuplicates int
	NewDuplicates int
	DupMissed     int
	DupNew        int

	DigestRan        bool
	DigestCandidates int
	DigestSections   int
	DigestEntries    int
	DigestShown      int
	DigestSkipped    int
	DigestOverlap    int
}

// Run replays Score over items (in batches, X posts separate from the rest)
// and Digest over the new digest candidates, then compares old and new
// thresholds, duplicate flags and feedback votes.
func Run(ctx context.Context, model Model, items []store.EvalItem, opts Options) (Report, error) {
	var rep Report
	batch := opts.Batch
	if batch <= 0 {
		batch = 25
	}
	digestMax := opts.DigestMax
	if digestMax <= 0 {
		digestMax = 80
	}
	digestMaxAlways := opts.DigestMaxAlways
	if digestMaxAlways <= 0 {
		digestMaxAlways = 30
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	rep.Items = len(items)
	titles := make(map[string]bool, len(items))
	byID := make(map[int64]store.EvalItem, len(items))
	var nonX, x []store.Item
	for _, it := range items {
		byID[it.ID] = it
		titles[it.Item.Title] = true
		item := it.Item
		// Replay the age the item had when it was fetched/scored, not its
		// age today (items in the database can be up to 30 days old).
		if !it.FetchedAt.IsZero() && !item.Published.IsZero() {
			age := it.FetchedAt.Sub(item.Published)
			if age < 0 {
				age = 0
			}
			item.Published = now.Add(-age)
		}
		if item.Source == "x" {
			x = append(x, item)
		} else {
			nonX = append(nonX, item)
		}
		if it.UrgentSent {
			rep.StoredPings++
		}
		if it.DigestSent {
			rep.StoredDigest++
		}
	}

	// Never pass evaluated items' own titles back as repeat context: the
	// model could mark or skip an item as a repeat of itself.
	reported := excludeTitles(opts.Reported, titles)
	sent := excludeTitles(opts.Sent, titles)

	scores := make(map[int64]store.Score, len(items))
	for _, group := range [][]store.Item{nonX, x} {
		for start := 0; start < len(group); start += batch {
			chunk := group[start:min(start+batch, len(group))]
			t := time.Now()
			got, err := model.Score(ctx, chunk, reported)
			rep.ScoreCalls++
			rep.ScoreTime += time.Since(t)
			if err != nil {
				return rep, fmt.Errorf("score: %w", err)
			}
			for _, sc := range got {
				if it, ok := byID[sc.ID]; ok {
					if !it.Item.Mention {
						sc.Score = max(0, min(10, sc.Score+opts.Bias[it.Item.Source]))
					}
					scores[sc.ID] = sc
				}
			}
		}
	}
	rep.Scored = len(scores)

	var oldAgree, newAgree int
	var oldLikedSum, newLikedSum, oldDislikedSum, newDislikedSum float64
	for _, it := range items {
		sc, ok := scores[it.ID]
		if !ok {
			continue
		}
		oldScore, newScore := it.Item.Score, sc.Score
		oldPing := oldScore >= opts.UrgentScore && !it.Duplicate && !it.Steering
		newPing := newScore >= opts.UrgentScore && !sc.Duplicate && !sc.Steering
		oldDigest := digestCandidate(it.Item, oldScore, opts.DigestScore, opts.AlwaysMinScore)
		newDigest := digestCandidate(it.Item, newScore, opts.DigestScore, opts.AlwaysMinScore)
		if oldPing {
			rep.OldPings++
		}
		if newPing {
			rep.NewPings++
		}
		if oldPing && newPing {
			rep.BothPings++
		}
		if oldDigest {
			rep.OldDigest++
		}
		if newDigest {
			rep.NewDigest++
		}
		if oldDigest && newDigest {
			rep.BothDigest++
		}
		if it.Duplicate {
			rep.OldDuplicates++
		}
		if sc.Duplicate {
			rep.NewDuplicates++
		}
		if it.Duplicate && !sc.Duplicate {
			rep.DupMissed++
		}
		if !it.Duplicate && sc.Duplicate {
			rep.DupNew++
		}
		if it.Vote == 0 {
			continue
		}
		rep.FeedbackVotes++
		oldSurfaced := digestCandidate(it.Item, oldScore, opts.DigestScore, opts.AlwaysMinScore)
		newSurfaced := digestCandidate(it.Item, newScore, opts.DigestScore, opts.AlwaysMinScore)
		if it.Vote > 0 {
			rep.Liked++
			if it.NearMiss {
				rep.NearLiked++
			}
			oldLikedSum += float64(oldScore)
			newLikedSum += float64(newScore)
			if oldSurfaced {
				oldAgree++
			}
			if newSurfaced {
				newAgree++
			}
		} else {
			rep.Disliked++
			if it.NearMiss {
				rep.NearDisliked++
			}
			oldDislikedSum += float64(oldScore)
			newDislikedSum += float64(newScore)
			if !oldSurfaced {
				oldAgree++
			}
			if !newSurfaced {
				newAgree++
			}
		}
	}
	if rep.FeedbackVotes > 0 {
		rep.OldAgree = float64(oldAgree) / float64(rep.FeedbackVotes)
		rep.NewAgree = float64(newAgree) / float64(rep.FeedbackVotes)
	}
	if rep.Liked > 0 {
		rep.OldLikedAvg = oldLikedSum / float64(rep.Liked)
		rep.NewLikedAvg = newLikedSum / float64(rep.Liked)
	}
	if rep.Disliked > 0 {
		rep.OldDislikedAvg = oldDislikedSum / float64(rep.Disliked)
		rep.NewDislikedAvg = newDislikedSum / float64(rep.Disliked)
	}

	var priority, rest []store.EvalItem
	for _, it := range items {
		sc, ok := scores[it.ID]
		if !ok {
			continue
		}
		if !digestCandidate(it.Item, sc.Score, opts.DigestScore, opts.AlwaysMinScore) {
			continue
		}
		if it.Item.Priority == store.PriorityDigest {
			priority = append(priority, it)
		} else {
			rest = append(rest, it)
		}
	}
	// PendingDigest order: priority "digest" items first (at most
	// DigestMaxAlways), then all other items scoring at least DigestScore,
	// each ordered by score descending, id ascending.
	byScore := func(list []store.EvalItem) {
		sort.SliceStable(list, func(i, j int) bool {
			si, sj := scores[list[i].ID].Score, scores[list[j].ID].Score
			if si != sj {
				return si > sj
			}
			return list[i].ID < list[j].ID
		})
	}
	byScore(priority)
	byScore(rest)
	if len(priority) > min(digestMaxAlways, digestMax) {
		priority = priority[:min(digestMaxAlways, digestMax)]
	}
	if rem := digestMax - len(priority); len(rest) > rem {
		rest = rest[:rem]
	}
	cands := append(priority, rest...)
	rep.DigestCandidates = len(cands)
	shown := map[int64]bool{}
	if len(cands) > 0 {
		rep.DigestRan = true
		itemList := make([]store.Item, len(cands))
		for i := range cands {
			itemList[i] = cands[i].Item
		}
		t := time.Now()
		sections, skipped, err := model.Digest(ctx, itemList, sent)
		rep.DigestCalls++
		rep.DigestTime += time.Since(t)
		if err != nil {
			return rep, fmt.Errorf("digest: %w", err)
		}
		rep.DigestSections = len(sections)
		rep.DigestSkipped = len(skipped)
		for _, s := range sections {
			rep.DigestEntries += len(s.Entries)
			for _, e := range s.Entries {
				for _, id := range e.ItemIDs {
					if _, ok := scores[id]; ok {
						shown[id] = true
					}
				}
			}
		}
		rep.DigestShown = len(shown)
	}
	for _, it := range items {
		if it.DigestSent && shown[it.ID] {
			rep.DigestOverlap++
		}
	}
	if opts.Usage != nil {
		rep.Usage = *opts.Usage
	}
	return rep, nil
}

// excludeTitles removes titles that match an evaluated item.
func excludeTitles(titles []string, skip map[string]bool) []string {
	out := make([]string, 0, len(titles))
	for _, t := range titles {
		if !skip[t] {
			out = append(out, t)
		}
	}
	return out
}

// digestCandidate matches PendingDigest: priority "digest" items count from
// alwaysMin up (mentions always) and all others from digestScore up,
// regardless of duplicate/steering.
func digestCandidate(it store.Item, score, digestScore, alwaysMin int) bool {
	if it.Priority == store.PriorityDigest {
		return it.Mention || score >= alwaysMin
	}
	return score >= digestScore
}

// String formats a human-readable eval report.
func (r Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "eval: %d items, %d scored\n", r.Items, r.Scored)
	fmt.Fprintf(&b, "claude calls: %d (score %d, digest %d); latency: %s (score %s, digest %s)\n",
		r.ScoreCalls+r.DigestCalls, r.ScoreCalls, r.DigestCalls,
		(r.ScoreTime + r.DigestTime).Round(time.Millisecond), r.ScoreTime.Round(time.Millisecond), r.DigestTime.Round(time.Millisecond))
	if r.Usage.InputTokens == 0 && r.Usage.OutputTokens == 0 && r.Usage.CostUSD == 0 {
		b.WriteString("usage: n/a (CLI reported no tokens or cost)\n")
	} else {
		fmt.Fprintf(&b, "usage: %d input tokens, %d output tokens, cost estimate $%.4f\n",
			r.Usage.InputTokens, r.Usage.OutputTokens, r.Usage.CostUSD)
	}
	if r.FeedbackVotes == 0 {
		b.WriteString("feedback: no votes in the fixture\n")
	} else {
		fmt.Fprintf(&b, "feedback: %d liked, %d disliked; agreement old %.0f%% new %.0f%% (old avg liked %.1f, disliked %.1f; new avg liked %.1f, disliked %.1f)\n",
			r.Liked, r.Disliked, r.OldAgree*100, r.NewAgree*100,
			r.OldLikedAvg, r.OldDislikedAvg, r.NewLikedAvg, r.NewDislikedAvg)
		if n := r.NearLiked + r.NearDisliked; n > 0 {
			fmt.Fprintf(&b, "near misses: %d liked, %d disliked (part of the feedback above)\n", r.NearLiked, r.NearDisliked)
		}
	}
	fmt.Fprintf(&b, "pings: stored %d; old threshold %d, new threshold %d, both %d\n",
		r.StoredPings, r.OldPings, r.NewPings, r.BothPings)
	fmt.Fprintf(&b, "digest items: stored %d; old threshold %d, new threshold %d, both %d\n",
		r.StoredDigest, r.OldDigest, r.NewDigest, r.BothDigest)
	fmt.Fprintf(&b, "duplicates: stored %d, new %d, missed %d, new flags %d\n",
		r.OldDuplicates, r.NewDuplicates, r.DupMissed, r.DupNew)
	if !r.DigestRan {
		b.WriteString("digest rerun: not run (no candidates)\n")
	} else {
		fmt.Fprintf(&b, "digest rerun: %d candidates, %d sections, %d entries, %d items shown, skipped %d; overlap with stored digest items %d/%d\n",
			r.DigestCandidates, r.DigestSections, r.DigestEntries, r.DigestShown, r.DigestSkipped, r.DigestOverlap, r.StoredDigest)
	}
	return b.String()
}
