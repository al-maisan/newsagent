package app

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/al-maisan/newsagent/internal/store"
)

// Stats returns what each source and X account brought in the last days
// days, and the totals of each day's runs. Sources and accounts (the configured ones) are listed even if they
// brought nothing. It only reads the database.
func (a *App) Stats(ctx context.Context, days int, sources, accounts []string) (string, error) {
	now := a.Now()
	since := now.AddDate(0, 0, -days)
	digest, urgent := a.DigestScore, max(a.UrgentScore, a.DigestScore)
	stats, err := a.Store.SourceStats(ctx, digest, urgent, since, now.Add(-scoreWindow))
	if err != nil {
		return "", fmt.Errorf("source stats: %w", err)
	}
	posts, err := a.Store.XPosts(ctx, since)
	if err != nil {
		return "", fmt.Errorf("X account stats: %w", err)
	}
	runs, err := a.Store.Runs(ctx, since)
	if err != nil {
		return "", fmt.Errorf("runs: %w", err)
	}
	for _, name := range sources {
		if !slices.ContainsFunc(stats, func(s store.SourceStat) bool { return s.Source == name }) {
			stats = append(stats, store.SourceStat{Source: name})
		}
	}
	slices.SortFunc(stats, func(x, y store.SourceStat) int {
		return cmp.Or(cmp.Compare(y.Items, x.Items), cmp.Compare(x.Source, y.Source))
	})
	newest := func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.In(a.Loc).Format("2006-01-02 15:04")
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Items fetched in the last %d days. Scores: percent of the scored items.\n\n", days)
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "source\titems\t%s\t%s\t%s\t%s\tfiltered\tmerged\tgiven up\twaiting\tin digests\tpings\tliked\tdisliked\tnewest\n",
		band(0, digest-3), band(max(0, digest-2), digest-1), band(digest, urgent-1), band(urgent, 10))
	for _, s := range stats {
		scored := s.Low + s.Near + s.Digest + s.Urgent
		pct := func(n int) string {
			if scored == 0 {
				return "-"
			}
			return fmt.Sprintf("%.0f%%", 100*float64(n)/float64(scored))
		}
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n", s.Source, s.Items,
			pct(s.Low), pct(s.Near), pct(s.Digest), pct(s.Urgent), s.Filtered, s.Merged, s.GivenUp, s.Waiting,
			s.Shown, s.Pings, s.Liked, s.Disliked, newest(s.Newest))
	}
	if err := w.Flush(); err != nil {
		return "", err
	}
	if len(runs) > 0 {
		b.WriteByte('\n')
		if err := writeDays(&b, runs, a.Loc); err != nil {
			return "", err
		}
	}
	if len(accounts) == 0 {
		return b.String(), nil
	}

	accounts = slices.Clone(accounts)
	slices.SortFunc(accounts, func(x, y string) int {
		x, y = strings.ToLower(x), strings.ToLower(y)
		return cmp.Or(cmp.Compare(posts[x].Posts, posts[y].Posts), cmp.Compare(x, y))
	})
	b.WriteByte('\n')
	fmt.Fprintln(w, "X account\tposts\tnewest")
	for _, acc := range accounts {
		p := posts[strings.ToLower(acc)]
		fmt.Fprintf(w, "%s\t%d\t%s\n", acc, p.Posts, newest(p.Newest))
	}
	if err := w.Flush(); err != nil {
		return "", err
	}
	return b.String(), nil
}

// band names a range of scores ("none" if no score is in it).
func band(from, to int) string {
	switch {
	case to < from:
		return "none"
	case to == from:
		return fmt.Sprintf("score %d", from)
	}
	return fmt.Sprintf("score %d-%d", from, to)
}
