package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/al-maisan/newsagent/internal/store"
)

const (
	kvQuiet    = "status:quiet_sources"
	kvSeen     = "status:seen_authors"
	quietEvery = 24 * time.Hour
	// A source needs this much history to be watched: quietMinArrivals
	// polls that brought something, over at least quietMinSpan.
	quietMinArrivals = 10
	quietMinSpan     = 14 * 24 * time.Hour
	// quietGaps times its longest gap so far is how long a source may bring
	// nothing. With less, or with fewer arrivals, accounts that post at
	// random are often named by mistake.
	quietGaps = 3
	// quietNames caps the names in one message (Telegram allows 4096 characters).
	quietNames = 30
)

// Watch is a feed or X account that checkQuiet watches.
type Watch struct {
	Name  string // shown in the message
	Items store.Origin
	// Source and Part tell where its fetches are recorded: the Source's name
	// and, if that is read in several parts, the part (see NoteFeeds).
	Source, Part string
}

// quietState is what checkQuiet remembers between polls.
type quietState struct {
	Checked int64 `json:"checked"`
	// Warned maps a name to its newest arrival when it was reported, so it is
	// reported again only after new items arrived.
	Warned map[string]int64 `json:"warned,omitempty"`
}

// seenState is when the watched X accounts last posted or reposted. The stored
// items don't tell: one belongs to the first account that brought it.
type seenState struct {
	Since int64            `json:"since"` // start of the record
	Last  map[string]int64 `json:"last"`  // by account, in lower case
}

func (a *App) seen(ctx context.Context) (seenState, error) {
	var st seenState
	raw, err := a.Store.Get(ctx, kvSeen)
	if err != nil {
		return st, err
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			slog.Warn("quiet sources: bad record of accounts, starting over", "err", err)
			st = seenState{}
		}
	}
	return st, nil
}

// noteSeen records the watched X accounts among the authors of fetched items,
// stored before or not. Problems are only logged.
func (a *App) noteSeen(ctx context.Context, items []store.Item, now time.Time) {
	watched := map[store.Origin]bool{}
	for _, w := range a.Watch {
		if w.Items.Author != "" {
			watched[w.Items] = true
		}
	}
	if len(watched) == 0 {
		return
	}
	st, err := a.seen(ctx)
	if err != nil {
		slog.Warn("quiet sources: read accounts", "err", err)
		return
	}
	changed := st.Since == 0
	if changed {
		st.Since = now.Unix()
	}
	last := map[string]int64{} // without accounts no longer watched
	for o := range watched {
		if at := st.Last[o.Author]; at != 0 {
			last[o.Author] = at
		}
	}
	for _, it := range items {
		o := store.Origin{Source: it.Source, Author: strings.ToLower(it.Author)}
		at := now.Unix()
		if !it.Published.IsZero() {
			at = min(at, it.Published.Unix())
		}
		if watched[o] && at > last[o.Author] {
			last[o.Author], changed = at, true
		}
	}
	if !changed {
		return
	}
	st.Last = last
	b, err := json.Marshal(st)
	if err == nil {
		err = a.Store.Set(ctx, kvSeen, string(b))
	}
	if err != nil {
		slog.Warn("quiet sources: save accounts", "err", err)
	}
}

// checkQuiet sends one message, at most once a day, naming the feeds and X
// accounts that used to bring items regularly and stopped, although their
// fetches work. Problems are only logged, like in Raise.
func (a *App) checkQuiet(ctx context.Context, now time.Time) {
	if a.QuietAfter <= 0 || len(a.Watch) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusTimeout)
	defer cancel()
	raw, err := a.Store.Get(ctx, kvQuiet)
	if err != nil {
		slog.Warn("quiet sources: read state", "err", err)
		return
	}
	var old quietState
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &old); err != nil {
			slog.Warn("quiet sources: bad state, starting over", "err", err)
			old = quietState{}
		}
	}
	if now.Sub(time.Unix(old.Checked, 0)) < quietEvery {
		return
	}
	arrivals, err := a.Store.Arrivals(ctx, now.Add(-store.Retention))
	if err != nil {
		slog.Warn("quiet sources: read arrivals", "err", err)
		return
	}
	seen, err := a.seen(ctx)
	if err != nil {
		slog.Warn("quiet sources: read accounts", "err", err)
		return
	}
	st := quietState{Checked: now.Unix(), Warned: map[string]int64{}}
	var lines []string
	for _, w := range a.Watch {
		times := arrivals[w.Items]
		if len(times) == 0 {
			continue
		}
		newest := times[len(times)-1]
		if w.Items.Author != "" {
			if at := time.Unix(seen.Last[w.Items.Author], 0); at.After(newest) {
				newest = at
			}
		}
		if old.Warned[w.Name] == newest.Unix() { // reported, still quiet
			st.Warned[w.Name] = newest.Unix()
			continue
		}
		limit, ok := quietLimit(times, a.QuietAfter)
		if !ok {
			continue
		}
		status := a.sourceStatus(ctx, w.Source)
		if w.Part != "" {
			status = status.Feeds[w.Part]
		}
		if status.OKSince == 0 { // unknown: saved by an older version, not read since
			continue
		}
		// Only time in which its fetches worked counts, and for an account
		// only since its posts are recorded.
		from := newest
		if since := time.Unix(seen.Since, 0); w.Items.Author != "" && since.After(from) {
			from = since
		}
		if since := time.Unix(status.OKSince, 0); since.After(from) {
			from = since
		}
		if time.Unix(status.LastOK, 0).Sub(from) <= limit {
			continue
		}
		st.Warned[w.Name] = newest.Unix()
		lines = append(lines, fmt.Sprintf("%s: last new item %s", w.Name, formatWhen(newest.Unix(), now, a.Loc)))
	}
	if len(lines) > 0 {
		n := len(lines)
		if n > quietNames {
			lines = append(lines[:quietNames], fmt.Sprintf("and %d more", n-quietNames))
		}
		if err := a.Send(ctx, "⚠️ <b>Gone quiet</b>\n"+esc(strings.Join(lines, "\n")+
			"\nFetching works, but they bring nothing new. Renamed, moved or closed?")); err != nil {
			slog.Warn("quiet sources: send", "err", err)
			return // the next poll tries again
		}
		slog.Info("quiet sources reported", "count", n)
	}
	b, err := json.Marshal(st)
	if err == nil {
		err = a.Store.Set(ctx, kvQuiet, string(b))
	}
	if err != nil {
		slog.Warn("quiet sources: save state", "err", err)
	}
}

// quietLimit returns how long a source with these arrivals (oldest first)
// may bring nothing: quietGaps times its longest gap so far, at least atLeast. ok is
// false if there is too little history to tell.
func quietLimit(arrivals []time.Time, atLeast time.Duration) (limit time.Duration, ok bool) {
	n := len(arrivals)
	if n < quietMinArrivals || arrivals[n-1].Sub(arrivals[0]) < quietMinSpan {
		return 0, false
	}
	limit = atLeast
	for i := 1; i < n; i++ {
		limit = max(limit, quietGaps*arrivals[i].Sub(arrivals[i-1]))
	}
	return limit, true
}
