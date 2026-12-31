package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/al-maisan/newsagent/internal/llm"
	newssources "github.com/al-maisan/newsagent/internal/sources"
)

const (
	kvLastPoll        = "status:last_poll"
	kvLastDigest      = "status:last_digest"
	kvLastHourly      = "status:last_hourly"
	kvLastFeedback    = "status:last_feedback"
	kvLastError       = "status:last_error"
	kvPollFailing     = "status:poll_failing_since"
	kvDigestFailing   = "status:digest_failing_since"
	kvModelFailing    = "status:model_failing_since"
	kvSourceStatus    = "status:source:"
	AlarmPoll         = "poll_stale"
	AlarmDigest       = "digest_stale"
	AlarmModel        = "model_failing"
	AlarmSourcePrefix = "source:"
	alarmRepeat       = 6 * time.Hour
	statusTimeout     = 30 * time.Second
)

type runError struct {
	At    int64  `json:"at"`
	Run   string `json:"run"`
	Error string `json:"error"`
}

// okGap is longer than the pause a daily read cap causes.
const okGap = 24 * time.Hour

type sourceStatus struct {
	Failures    int    `json:"failures"`
	LastError   string `json:"last_error,omitempty"`
	LastErrorAt int64  `json:"last_error_at,omitempty"`
	LastOK      int64  `json:"last_ok,omitempty"`
	// OKSince is since when fetches have worked, apart from outages of up to
	// okGap.
	OKSince int64 `json:"ok_since,omitempty"`
	// Feeds are the parts of a source that is read in several (see NoteFeeds).
	Feeds map[string]sourceStatus `json:"feeds,omitempty"`
}

// finishRun records a poll, digest or feedback run's outcome in kv and
// checks the stale-run alarms. It uses a fresh context so a timed-out run
// can still record its error and alarm.
func (a *App) finishRun(ctx context.Context, run string, err error) {
	now := a.Now()
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusTimeout)
	defer cancel()
	if run == "feedback" {
		if err == nil {
			if serr := a.Store.Set(wctx, kvLastFeedback, strconv.FormatInt(now.Unix(), 10)); serr != nil {
				slog.Warn("status: save feedback success", "err", serr)
			}
		} else {
			a.recordError(wctx, run, now, err)
		}
		return
	}
	if run == "poll" && modelBusy(err) {
		a.recordError(wctx, run, now, err)
		a.markRunSuccess(wctx, kvLastPoll, kvPollFailing, AlarmPoll, now)
		a.checkModel(wctx, now, err)
	} else if err == nil {
		switch run {
		case "poll":
			a.modelWorks(wctx)
			a.markRunSuccess(wctx, kvLastPoll, kvPollFailing, AlarmPoll, now)
		case "digest":
			a.markRunSuccess(wctx, kvLastDigest, kvDigestFailing, AlarmDigest, now)
		case "hourly":
			if serr := a.Store.Set(wctx, kvLastHourly, strconv.FormatInt(now.Unix(), 10)); serr != nil {
				slog.Warn("status: save hourly success", "err", serr)
			}
			a.heartbeat(wctx)
		}
	} else {
		a.recordError(wctx, run, now, err)
		if run == "poll" {
			a.setFailingSince(wctx, kvPollFailing, now)
		} else if run == "digest" {
			a.setFailingSince(wctx, kvDigestFailing, now)
		}
	}
	a.checkStale(wctx, now)
}

// modelBusy reports whether err consists only of temporary model failures
// (usage limit, overload, timeout, CLI crash).
func modelBusy(err error) bool {
	switch e := err.(type) {
	case *llm.TransientError:
		return true
	case interface{ Unwrap() []error }:
		for _, err := range e.Unwrap() {
			if !modelBusy(err) {
				return false
			}
		}
		return len(e.Unwrap()) > 0
	case interface{ Unwrap() error }:
		return modelBusy(e.Unwrap())
	}
	return false
}

// checkModel alarms when polls could not use the model for PollAfter. The
// usage limit has its own alarm.
func (a *App) checkModel(ctx context.Context, now time.Time, err error) {
	if a.PollAfter <= 0 || llm.IsUsageLimit(err) {
		return
	}
	a.setFailingSince(ctx, kvModelFailing, now)
	v, gerr := a.Store.Get(ctx, kvModelFailing)
	if gerr != nil {
		slog.Warn("status: read model failing since", "err", gerr)
		return
	}
	since := time.Unix(parseUnix(v), 0)
	if v == "" || now.Sub(since) < a.PollAfter {
		return
	}
	a.Raise(ctx, AlarmModel, "Claude keeps failing",
		fmt.Sprintf("No scoring for %s; new items are kept and retried. Last error: %s", now.Sub(since).Round(time.Minute), clip(err.Error(), 300)), alarmRepeat)
}

// modelWorks ends an episode of checkModel.
func (a *App) modelWorks(ctx context.Context) {
	if v, err := a.Store.Get(ctx, kvModelFailing); err != nil || v == "" {
		return
	}
	if err := a.Store.Set(ctx, kvModelFailing, ""); err != nil {
		slog.Warn("status: clear model failing since", "err", err)
	}
	a.Clear(ctx, AlarmModel)
}

func (a *App) heartbeat(ctx context.Context) {
	if a.Heartbeat == nil {
		return
	}
	if err := a.Heartbeat(ctx); err != nil {
		slog.Warn("heartbeat failed", "err", err)
	}
}

// Watchdog checks the stale-run alarms without running a poll or digest, so
// a periodic timer can still detect that the poll or daily digest timer has
// stopped. It sends no heartbeat.
func (a *App) Watchdog(ctx context.Context) error {
	now := a.Now()
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusTimeout)
	defer cancel()
	a.checkStale(wctx, now)
	return nil
}

func (a *App) markRunSuccess(ctx context.Context, lastKey, failKey, alarmKey string, now time.Time) {
	if err := a.Store.Set(ctx, lastKey, strconv.FormatInt(now.Unix(), 10)); err != nil {
		slog.Warn("status: save success", "key", lastKey, "err", err)
	}
	if failKey != "" {
		if err := a.Store.Set(ctx, failKey, ""); err != nil {
			slog.Warn("status: clear failing since", "key", failKey, "err", err)
		}
	}
	if alarmKey != "" {
		a.Clear(ctx, alarmKey)
	}
	a.heartbeat(ctx)
}

func (a *App) setFailingSince(ctx context.Context, key string, now time.Time) {
	v, err := a.Store.Get(ctx, key)
	if err != nil {
		slog.Warn("status: read failing since", "key", key, "err", err)
		return
	}
	if v != "" {
		return
	}
	if err := a.Store.Set(ctx, key, strconv.FormatInt(now.Unix(), 10)); err != nil {
		slog.Warn("status: save failing since", "key", key, "err", err)
	}
}

func (a *App) recordError(ctx context.Context, run string, now time.Time, err error) {
	b, merr := json.Marshal(runError{At: now.Unix(), Run: run, Error: clip(err.Error(), 300)})
	if merr != nil {
		return
	}
	if serr := a.Store.Set(ctx, kvLastError, string(b)); serr != nil {
		slog.Warn("status: save last error", "err", serr)
	}
}

// noteSource saves a source's consecutive fetch-failure count and raises or
// clears its alarm.
func (a *App) noteSource(ctx context.Context, name string, now time.Time, fetchErr error) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusTimeout)
	defer cancel()
	st := a.sourceStatus(wctx, name)
	recovered := st.note(now, fetchErr)
	a.saveSourceStatus(wctx, name, st)
	a.sourceAlarm(wctx, name, st, recovered)
}

// NoteFeeds does the same for the feeds of a source that was read only in
// part (see sources.Feeds). A feed that was not tried keeps its count, one
// that is no longer configured is forgotten.
func (a *App) NoteFeeds(ctx context.Context, source string, outcomes map[string]error) {
	now := a.Now()
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusTimeout)
	defer cancel()
	st := a.sourceStatus(wctx, source)
	old := st.Feeds
	st.Feeds = map[string]sourceStatus{}
	recovered := map[string]bool{}
	for feed, err := range outcomes {
		fs := old[feed]
		if !errors.Is(err, newssources.ErrSkipped) {
			recovered[feed] = fs.note(now, err)
		}
		st.Feeds[feed] = fs
	}
	a.saveSourceStatus(wctx, source, st)
	for feed, fs := range st.Feeds {
		if !errors.Is(outcomes[feed], newssources.ErrSkipped) {
			a.sourceAlarm(wctx, source+"/"+feed, fs, recovered[feed])
		}
	}
	for feed := range old {
		if _, ok := outcomes[feed]; !ok {
			a.Clear(wctx, AlarmSourcePrefix+source+"/"+feed)
		}
	}
}

// note counts a fetch and reports whether it ended a row of failures.
func (st *sourceStatus) note(now time.Time, err error) (recovered bool) {
	if err != nil {
		st.Failures++
		st.LastError = clip(err.Error(), 300)
		st.LastErrorAt = now.Unix()
		return false
	}
	recovered = st.Failures > 0
	st.Failures, st.LastError, st.LastErrorAt = 0, "", 0
	if st.OKSince == 0 || now.Sub(time.Unix(st.LastOK, 0)) > okGap {
		st.OKSince = now.Unix()
	}
	st.LastOK = now.Unix()
	return recovered
}

func (a *App) sourceStatus(ctx context.Context, name string) sourceStatus {
	var st sourceStatus
	if raw, err := a.Store.Get(ctx, kvSourceStatus+name); err == nil && raw != "" {
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			return sourceStatus{}
		}
	}
	return st
}

func (a *App) saveSourceStatus(ctx context.Context, name string, st sourceStatus) {
	b, err := json.Marshal(st)
	if err == nil {
		err = a.Store.Set(ctx, kvSourceStatus+name, string(b))
	}
	if err != nil {
		slog.Warn("status: save source", "source", name, "err", err)
	}
}

func (a *App) sourceAlarm(ctx context.Context, name string, st sourceStatus, recovered bool) {
	if recovered {
		a.Clear(ctx, AlarmSourcePrefix+name)
	}
	if a.SourceFailures > 0 && st.Failures >= a.SourceFailures {
		a.Raise(ctx, AlarmSourcePrefix+name, "Source keeps failing: "+name,
			fmt.Sprintf("Fetch failed %d times in a row: %s", st.Failures, st.LastError), alarmRepeat)
	}
}

// checkStale raises the poll and digest stale alarms when their last success
// is too old, or when they have never succeeded and failures have lasted
// long enough. It stores the first-failure time for that case.
func (a *App) checkStale(ctx context.Context, now time.Time) {
	a.checkStaleRun(ctx, now, kvLastPoll, kvPollFailing, AlarmPoll, a.PollAfter, "poll")
	a.checkStaleRun(ctx, now, kvLastDigest, kvDigestFailing, AlarmDigest, a.DigestAfter, "digest")
}

func (a *App) checkStaleRun(ctx context.Context, now time.Time, lastKey, failKey, alarmKey string, after time.Duration, run string) {
	if after <= 0 {
		return
	}
	last, err := a.Store.Get(ctx, lastKey)
	if err != nil {
		slog.Warn("status: read last success", "key", lastKey, "err", err)
		return
	}
	var since time.Time
	var sinceStr string
	if last != "" {
		ts, perr := strconv.ParseInt(last, 10, 64)
		if perr != nil {
			return
		}
		since = time.Unix(ts, 0)
		if now.Sub(since) < after {
			return
		}
		sinceStr = "last success " + formatWhen(ts, now, time.UTC)
	} else {
		failing, err := a.Store.Get(ctx, failKey)
		if err != nil {
			slog.Warn("status: read failing since", "key", failKey, "err", err)
			return
		}
		if failing == "" {
			if err := a.Store.Set(ctx, failKey, strconv.FormatInt(now.Unix(), 10)); err != nil {
				slog.Warn("status: save failing since", "key", failKey, "err", err)
			}
			return
		}
		ts, perr := strconv.ParseInt(failing, 10, 64)
		if perr != nil {
			return
		}
		since = time.Unix(ts, 0)
		if now.Sub(since) < after {
			return
		}
		sinceStr = "failing since " + formatWhen(ts, now, time.UTC)
	}
	detail := fmt.Sprintf("No successful %s for %s (%s). Check the timer and the journal.", run, now.Sub(since).Round(time.Minute), sinceStr)
	title := "No successful poll"
	if run == "digest" {
		title = "No successful digest"
	}
	a.Raise(ctx, alarmKey, title, detail, alarmRepeat)
}

func formatWhen(ts int64, now time.Time, loc *time.Location) string {
	if ts == 0 {
		return "never"
	}
	t := time.Unix(ts, 0)
	return t.In(loc).Format("2006-01-02 15:04 MST") + " (" + formatAge(now.Sub(t)) + " ago)"
}

// formatAge returns "5m", "3h5m" or, from 2 days on, "12 days".
func formatAge(age time.Duration) string {
	switch m := int(max(age, 0).Round(time.Minute) / time.Minute); {
	case m < 60:
		return fmt.Sprintf("%dm", m)
	case m < 48*60:
		return fmt.Sprintf("%dh%dm", m/60, m%60)
	default:
		return fmt.Sprintf("%d days", m/(24*60))
	}
}

func parseUnix(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// Status returns a human-readable summary of the last runs, backlog, daily
// read spend, source health and the last error.
func (a *App) Status(ctx context.Context) (string, error) {
	now := a.Now()
	loc := a.Loc
	if loc == nil {
		loc = time.UTC
	}
	get := func(key string) string {
		v, err := a.Store.Get(ctx, key)
		if err != nil {
			slog.Warn("status: read", "key", key, "err", err)
			return ""
		}
		return v
	}
	var b strings.Builder
	fmt.Fprintf(&b, "last successful poll:     %s\n", formatWhen(parseUnix(get(kvLastPoll)), now, loc))
	fmt.Fprintf(&b, "last successful digest:   %s\n", formatWhen(parseUnix(get(kvLastDigest)), now, loc))
	fmt.Fprintf(&b, "last successful hourly:   %s\n", formatWhen(parseUnix(get(kvLastHourly)), now, loc))
	fmt.Fprintf(&b, "last successful feedback: %s\n", formatWhen(parseUnix(get(kvLastFeedback)), now, loc))
	counts, err := a.Store.Counts(ctx, a.pingRules(now), a.DigestScore, a.AlwaysMinScore, now)
	if err != nil {
		return "", fmt.Errorf("status counts: %w", err)
	}
	fmt.Fprintf(&b, "pending:                  %d unscored, %d pings, %d digest items (%d stored)\n",
		counts.Unscored, counts.PendingPings, counts.PendingDigests, counts.Items)
	xReads := parseUnix(get(newssources.XReadsKey(now)))
	xsReads := parseUnix(get(newssources.XSearchReadsKey(now)))
	fmt.Fprintf(&b, "reads today (UTC):        x %d", xReads)
	if a.XMaxPerDay > 0 {
		fmt.Fprintf(&b, "/%d", a.XMaxPerDay)
	}
	fmt.Fprintf(&b, ", SocialData %d", xsReads)
	if a.XSearchMaxPerDay > 0 {
		fmt.Fprintf(&b, "/%d", a.XSearchMaxPerDay)
	}
	b.WriteByte('\n')

	ok, failing := 0, 0
	var sourceLines []string
	for _, src := range a.Sources {
		st := a.sourceStatus(ctx, src.Name)
		n := len(sourceLines)
		add := func(name string, st sourceStatus) {
			if st.Failures > 0 {
				sourceLines = append(sourceLines, fmt.Sprintf("  %s: %d failures in a row, last error %s: %s",
					name, st.Failures, formatWhen(st.LastErrorAt, now, loc), st.LastError))
			}
		}
		add(src.Name, st)
		for _, feed := range slices.Sorted(maps.Keys(st.Feeds)) {
			add(src.Name+"/"+feed, st.Feeds[feed])
		}
		if len(sourceLines) > n {
			failing++
		} else {
			ok++
		}
	}
	fmt.Fprintf(&b, "sources:                  %d ok, %d failing\n", ok, failing)
	for _, line := range sourceLines {
		b.WriteString(line + "\n")
	}
	if raw := get(kvLastError); raw == "" {
		b.WriteString("last error:               none\n")
	} else {
		var re runError
		if err := json.Unmarshal([]byte(raw), &re); err != nil {
			fmt.Fprintf(&b, "last error:               %s\n", raw)
		} else {
			fmt.Fprintf(&b, "last error:               %s %s: %s\n", formatWhen(re.At, now, loc), re.Run, re.Error)
		}
	}
	return b.String(), nil
}
