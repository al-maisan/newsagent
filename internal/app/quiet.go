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
	st := quietState{Checked: now.Unix(), Warned: map[string]int64{}}
	var lines []string
	for _, w := range a.Watch {
		times := arrivals[w.Items]
		if len(times) == 0 {
			continue
		}
		newest := times[len(times)-1]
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
		// Only time in which its fetches worked counts.
		from := newest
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
