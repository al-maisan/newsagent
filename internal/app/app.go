// Package app runs the poll and digest jobs.
package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/al-maisan/newsagent/internal/llm"
	newssources "github.com/al-maisan/newsagent/internal/sources"
	"github.com/al-maisan/newsagent/internal/store"
	"github.com/al-maisan/newsagent/internal/telegram"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/text/unicode/norm"
)

// Source is one named item fetcher. Fetch may also return a commit func that
// saves the source's read position; it is called only after the items are
// stored, so a failed store can't skip items (X bills every post read).
// sources.ErrSkipped means nothing was read on purpose.
type Source struct {
	Name  string
	Fetch func(ctx context.Context) (items []store.Item, commit func(context.Context) error, err error)
}

// Model scores items, checks them before a ping and writes digests.
type Model interface {
	Score(ctx context.Context, items []store.Item, alreadyReported []string) ([]store.Score, error)
	CheckUrgent(ctx context.Context, it store.Item) (llm.Check, error)
	Digest(ctx context.Context, items []store.Item, alreadySent []string) ([]llm.Section, []int64, error)
}

// App wires sources, storage, the model and Telegram together.
type App struct {
	Store         *store.Store
	Sources       []Source
	Model         Model
	Send          func(ctx context.Context, html string) error
	Now           func() time.Time
	Loc           *time.Location
	MaxAge        time.Duration
	UrgentScore   int
	DigestScore   int
	MaxUrgentPoll int
	// FetchTimeout bounds fetching all sources together (0: only the
	// context's deadline does).
	FetchTimeout time.Duration
	// ScoreBudget is the time a scoring batch may take: a batch starts only
	// while at least this much is left before the context's deadline, so
	// pings and pruning still get to run (0: no check).
	ScoreBudget time.Duration
	// CheckBudget is the time a check before a ping may take, the ping
	// included: a check starts only while at least this much is left before
	// the context's deadline (0: no check). Unchecked items wait.
	CheckBudget time.Duration
	// DigestBudget is the time a digest's model call and its sending may
	// take: after a temporary failure the call is repeated once, DigestRetryWait
	// later, if this much is still left then (0: no check).
	DigestBudget, DigestRetryWait time.Duration
	// ScoreBatch is the number of items per scoring call (0: scoreBatch).
	ScoreBatch int
	// Drop matches items to leave out of scoring (see DropPattern); nil:
	// none. Mentions and digest items are never dropped.
	Drop  *regexp.Regexp
	run   store.Run                     // the record of the current poll or digest (see saveRun)
	until func(time.Time) time.Duration // time left until a deadline; nil: time.Until (tests)
	// DailyRecap makes daily digests repeat what hourly updates showed since
	// the last daily; off, every item appears in one message only.
	DailyRecap bool
	Labels     map[string]string // source name -> display label
	// Follows are X usernames whose mentions may ping (see store.PingRules).
	Follows []string
	// NeverPing are sources whose items reach the digest but never ping.
	NeverPing []string
	// Bias is added to the model's score of a source's items (not
	// mentions) before it is stored, clamped to 0..10.
	Bias map[string]int
	// MaxPingAge: items published (undated: fetched) longer ago never ping;
	// they can still reach the digest (0: no limit).
	MaxPingAge time.Duration
	// Quiet, if set, reports whether pings sent at that time make no sound.
	Quiet func(time.Time) bool
	// RescoreHN and RescoreX are the HN points and X likes at which an item
	// that scored below DigestScore is scored once more (see
	// store.RescoreRising; 0: off).
	RescoreHN, RescoreX int
	// AlwaysMinScore is the score posts of always-digest accounts need to
	// reach a digest (0: none).
	AlwaysMinScore int
	// BRICS and World are the sources (feed names) of the digest's BRICS
	// quota: BRICSShare is the minimum percent of BRICS items among the
	// BRICS and world items of a digest (0 or no World sources: no quota).
	BRICS, World map[string]bool
	BRICSShare   int
	// NearMisses is how many items that scored just below DigestScore a daily
	// digest shows for voting (0: none; needs Feedback).
	NearMisses int
	// Feedback, if set, lets ReadFeedback read the reader's votes and adds
	// vote buttons and line numbers to pings and digests (off by default;
	// see Feedback).
	Feedback *Feedback
	// PollAfter and DigestAfter alarm when no poll / digest succeeded for
	// this long (0: off). SourceFailures alarms when a source's fetch fails
	// this many times in a row (0: off).
	PollAfter, DigestAfter time.Duration
	SourceFailures         int
	// QuietAfter is the least time without new items after which a source of
	// Watch counts as gone quiet (0: off; see checkQuiet).
	QuietAfter time.Duration
	Watch      []Watch
	// Heartbeat, if set, is called after every successful poll or digest for
	// external host-down monitoring.
	Heartbeat func(ctx context.Context) error
	// Daily read caps for newsagent status display (0: omitted).
	XMaxPerDay, XSearchMaxPerDay int
}

const (
	scoreBatch      = 25
	maxScoreItems   = 200 // per poll, in batches of ScoreBatch; deadline checks may stop earlier
	scoreWindow     = 48 * time.Hour
	urgentWindow    = 24 * time.Hour
	reportedWindow  = 7 * 24 * time.Hour // pinged titles the scoring model is told about
	digestWindow    = 36 * time.Hour
	digestMaxItems  = 80
	digestMaxAlways = 30             // always-digest items per digest; the rest is for news
	sentWindow      = 24 * time.Hour // earlier digests the model is told about
	maxSentTitles   = 150
	chunkLimit      = 4000          // below telegram.MaxLen to leave headroom
	limitRepeat     = 6 * time.Hour // reminder interval while the usage limit lasts
	kvAlarm         = "alarm:"      // + key: when the alarm last went out
	maxEntryRunes   = 600
	maxClockSkew    = 24 * time.Hour // publish dates later than now+this are ignored
	markTimeout     = 10 * time.Second
	maxFetches      = 8 // sources fetched at the same time
	checksPerPing   = 2 // checks per poll: this times max_urgent_per_poll
	// maxURLBytes caps an item's links (HTML-escaped, as sent), so one link
	// tag always fits into a Telegram message part. Clipping would break the
	// link, so a longer URL is replaced by the discussion link, or the item
	// is skipped if that is missing or too long as well.
	maxURLBytes = 2048
)

// digestCandidates are the items read for a digest with the BRICS quota,
// so world items held back leave room for others.
const digestCandidates = 400

// quotaWindow: the BRICS quota counts the items digests showed in this
// time, so small hourly updates can use what earlier digests left.
const quotaWindow = 24 * time.Hour

// Poll fetches all sources, scores new items and sends urgent pings. If only
// the model was not available (see modelBusy), the poll still succeeds: the
// new items are stored and wait. The usage-limit and AlarmModel alarms and
// newsagent status report it.
func (a *App) Poll(ctx context.Context) (err error) {
	now := a.Now()
	a.run = store.Run{Start: now}
	defer func() {
		a.finishRun(ctx, "poll", err)
		a.saveRun(ctx, "poll", err)
		if modelBusy(err) {
			slog.Warn("poll done, but the model is not available, items wait", "err", err)
			err = nil
		}
	}()
	var errs []error
	failed := 0
	results := a.fetchAll(ctx)
	// Stored one after another, in the order of Sources: of a story two
	// sources report, the first one's item counts.
	for i, src := range a.Sources {
		items, commit, err := results[i].items, results[i].commit, results[i].err
		if errors.Is(err, newssources.ErrSkipped) {
			continue // says nothing about the source: keep its failure count and alarm
		}
		if err != nil {
			failed++
			slog.Warn("fetch failed", "source", src.Name, "err", err)
			a.noteSource(ctx, src.Name, now, err)
			continue
		}
		a.noteSource(ctx, src.Name, now, nil)
		fresh := items[:0]
		skipped, replaced, dropped := 0, 0, 0
		for _, it := range items {
			if len(esc(it.DiscussURL)) > maxURLBytes {
				dropped++
				it.DiscussURL = ""
			}
			if len(esc(it.URL)) > maxURLBytes {
				if it.DiscussURL == "" {
					skipped++
					continue
				}
				replaced++
				it.URL, it.DiscussURL = it.DiscussURL, ""
			}
			// A date far in the future is wrong; treat the item as undated,
			// so it is kept as long as undated items and not seen as new
			// again after pruning.
			if it.Published.After(now.Add(maxClockSkew)) {
				it.Published = time.Time{}
			}
			if it.OriginalPublished.After(now.Add(maxClockSkew)) {
				it.OriginalPublished = time.Time{}
			}
			if it.Published.IsZero() || now.Sub(it.Published) <= a.MaxAge {
				fresh = append(fresh, it)
			}
		}
		if skipped+replaced+dropped > 0 {
			slog.Warn("links too long", "source", src.Name, "max_bytes", maxURLBytes, "items_skipped", skipped,
				"links_replaced_by_discussion", replaced, "discussion_links_dropped", dropped)
		}
		n, err := a.Store.Insert(ctx, fresh, now)
		if err != nil {
			return fmt.Errorf("store %s: %w", src.Name, err)
		}
		slog.Info("fetched", "source", src.Name, "items", len(items), "new", n)
		a.noteSeen(ctx, fresh, now)
		a.run.New += n
		if commit != nil {
			// The items are stored: at worst the next poll reads them again.
			if err := commit(ctx); err != nil {
				slog.Warn("saving read position failed", "source", src.Name, "err", err)
				errs = append(errs, fmt.Errorf("commit %s: %w", src.Name, err))
			}
		}
	}
	if failed > 0 && failed == len(a.Sources) {
		errs = append(errs, errors.New("all sources failed"))
	}
	// Items whose engagement grew since they were scored low get one more
	// score in this poll. A failure here only delays that.
	rising := store.Rising{MinScore: a.DigestScore, HNPoints: a.RescoreHN, XLikes: a.RescoreX}
	if n, err := a.Store.RescoreRising(ctx, rising, now.Add(-scoreWindow)); err != nil {
		errs = append(errs, fmt.Errorf("rescore rising: %w", err))
	} else if n > 0 {
		slog.Info("rising items queued for one more score", "count", n)
	}
	// Pings left over from earlier polls go out before scoring, which can
	// take most of the run; both rounds share the per-poll caps. If the first
	// round stopped on a send, mark or check error, the second is skipped: a
	// ping that went out but could not be marked would be sent again.
	q := &urgentQuota{pings: a.MaxUrgentPoll, checks: checksPerPing * a.MaxUrgentPoll, tried: map[int64]bool{}}
	stopped, err := a.sendUrgent(ctx, now, q)
	if err != nil {
		errs = append(errs, err)
	}
	if err := a.score(ctx, now); err != nil {
		errs = append(errs, err)
	}
	if !stopped {
		if _, err := a.sendUrgent(ctx, now, q); err != nil {
			errs = append(errs, err)
		}
	}
	if n, err := a.Store.Prune(ctx, now); err != nil {
		errs = append(errs, fmt.Errorf("prune: %w", err))
	} else if n > 0 {
		slog.Info("pruned old items", "count", n)
	}
	a.noteSeen(ctx, nil, now) // starts the record even if every X source was skipped
	a.checkQuiet(ctx, now)
	return errors.Join(errs...)
}

type fetchResult struct {
	items  []store.Item
	commit func(context.Context) error
	err    error
}

// fetchAll fetches all sources, up to maxFetches at once, and returns their
// results in the order of Sources. Sources not done after FetchTimeout fail.
func (a *App) fetchAll(ctx context.Context) []fetchResult {
	if a.FetchTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.FetchTimeout)
		defer cancel()
	}
	out := make([]fetchResult, len(a.Sources))
	slots := make(chan struct{}, maxFetches)
	var wg sync.WaitGroup
	for i, src := range a.Sources {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			r := &out[i]
			r.items, r.commit, r.err = src.Fetch(ctx)
		}()
	}
	wg.Wait()
	return out
}

func (a *App) score(ctx context.Context, now time.Time) error {
	batch := cmp.Or(a.ScoreBatch, scoreBatch)
	called := false // some batch went to the model
	for done := 0; done < maxScoreItems; {
		items, err := a.Store.ScoreBatch(ctx, now.Add(-scoreWindow), min(batch, maxScoreItems-done))
		if err != nil || len(items) == 0 {
			return err
		}
		// Dropped items leave the queue without a model call, so they don't
		// count against maxScoreItems.
		if items, err = a.drop(ctx, items); err != nil {
			return err
		}
		if len(items) == 0 {
			continue
		}
		done += len(items)
		if left, ok := a.timeLeft(ctx); ok && a.ScoreBudget > 0 && left < a.ScoreBudget {
			slog.Warn("scoring stopped: too little time left, the rest waits for the next poll", "next_batch", len(items), "left", left.Round(time.Second), "need", a.ScoreBudget)
			if !called {
				// If every poll ended here, nothing would ever be scored.
				return errors.New("no time left to score any item")
			}
			return nil
		}
		called = true
		reported, err := a.ScoreReportedTitles(ctx, now)
		if err != nil {
			return err
		}
		ids := make([]int64, len(items))
		for i, it := range items {
			ids[i] = it.ID
		}
		scores, err := a.Model.Score(ctx, items, reported)
		a.usageLimitAlarm(ctx, err)
		if err != nil {
			if n := countMentions(items); n > 0 {
				slog.Warn("mentions left unscored", "count", n, "err", err)
			}
			if llm.IsTransient(err) {
				// Counted separately, with a higher cap, so a batch that
				// always fails "transiently" can't block newer items forever.
				// The plan's usage limit is not the items' fault: it pauses
				// all calls, so those items wait (within scoreWindow) instead.
				if !llm.IsUsageLimit(err) {
					if serr := a.Store.CountScoreRetry(ctx, ids); serr != nil {
						return errors.Join(err, serr)
					}
				}
				return fmt.Errorf("score (will retry): %w", err)
			}
			// Count the attempt so a batch that always fails is given up.
			if serr := a.Store.SaveScores(ctx, ids, nil); serr != nil {
				return errors.Join(err, serr)
			}
			return fmt.Errorf("score: %w", err)
		}
		scores = a.rescoreWithoutSteering(ctx, items, reported, scores)
		a.applyBias(items, scores)
		if err := a.Store.SaveScores(ctx, ids, scores); err != nil {
			return fmt.Errorf("save scores: %w", err)
		}
		slog.Info("scored", "items", len(items), "scored", len(scores))
		a.run.Scored += len(scores)
		scored := make(map[int64]bool, len(scores))
		for _, sc := range scores {
			scored[sc.ID] = true
		}
		if n := countUnscoredMentions(items, scored); n > 0 {
			slog.Warn("mentions not scored, not pinged", "count", n)
		}
		// Items the model skipped would come back first in the next batch;
		// leave them for the next poll instead of using up their attempts now.
		if len(scores) < len(items) {
			return nil
		}
	}
	return nil
}

// rescoreWithoutSteering scores the batch once more without the items the
// model flagged as steering (their text tries to instruct the rater), since
// such text can push the other items' scores down or get them marked as
// duplicates. The second scores replace the first ones; flagged items keep
// theirs and never ping (store.PingRules). At most one extra call per batch:
// items the second call flags are not re-scored again. If the call can't run
// (too little time left) or fails, the first scores stand, so no item is lost.
func (a *App) rescoreWithoutSteering(ctx context.Context, items []store.Item, reported []string, scores []store.Score) []store.Score {
	flagged := map[int64]bool{}
	var ids []int64
	for _, sc := range scores {
		if sc.Steering {
			flagged[sc.ID] = true
			ids = append(ids, sc.ID)
		}
	}
	if len(flagged) == 0 {
		return scores
	}
	// Ids only: the flagged text is hostile and must not reach the logs.
	slog.Warn("items flagged as steering, they never ping", "ids", ids)
	var rest []store.Item
	for _, it := range items {
		if !flagged[it.ID] {
			rest = append(rest, it)
		}
	}
	if len(rest) == 0 {
		return scores
	}
	if left, ok := a.timeLeft(ctx); ok && a.ScoreBudget > 0 && left < a.ScoreBudget {
		slog.Warn("re-score without steering items skipped: too little time left, first scores kept", "items", len(rest), "left", left.Round(time.Second), "need", a.ScoreBudget)
		return scores
	}
	second, err := a.Model.Score(ctx, rest, reported)
	a.usageLimitAlarm(ctx, err)
	if err != nil {
		slog.Warn("re-score without steering items failed, first scores kept", "items", len(rest), "err", err)
		return scores
	}
	byID := make(map[int64]store.Score, len(second))
	for _, sc := range second {
		byID[sc.ID] = sc
	}
	for i, sc := range scores {
		if s2, ok := byID[sc.ID]; ok {
			scores[i] = s2
			delete(byID, sc.ID)
		}
	}
	// Items only the second call scored (the first one left them out).
	for _, it := range rest {
		if sc, ok := byID[it.ID]; ok {
			scores = append(scores, sc)
		}
	}
	slog.Info("re-scored without steering items", "items", len(rest), "scored", len(second))
	return scores
}

// applyBias adds each source's bias to the model's scores. The biased score
// counts for both thresholds; a ping still needs the check before it.
// Mentions are rated on their own scale (should the reader reply?), so
// they keep the model's score.
func (a *App) applyBias(items []store.Item, scores []store.Score) {
	if len(a.Bias) == 0 {
		return
	}
	byID := make(map[int64]store.Item, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}
	for i := range scores {
		if it := byID[scores[i].ID]; !it.Mention {
			scores[i].Score = max(0, min(10, scores[i].Score+a.Bias[it.Source]))
		}
	}
}

// drop marks the items a.Drop matches as filtered, without a model call,
// and returns the others. Mentions and digest items are always scored.
func (a *App) drop(ctx context.Context, items []store.Item) ([]store.Item, error) {
	if a.Drop == nil {
		return items, nil
	}
	var keep []store.Item
	var ids []int64
	var scores []store.Score
	for _, it := range items {
		if it.Mention || it.Priority == store.PriorityDigest || !a.Drop.MatchString(norm.NFKC.String(it.Title+"\n"+it.Text)) {
			keep = append(keep, it)
			continue
		}
		ids = append(ids, it.ID)
		scores = append(scores, store.Score{ID: it.ID, Score: store.ScoreFiltered})
	}
	if len(ids) == 0 {
		return items, nil
	}
	if err := a.Store.SaveScores(ctx, ids, scores); err != nil {
		return nil, fmt.Errorf("save filtered: %w", err)
	}
	slog.Info("filtered by filter.drop", "items", len(ids))
	return keep, nil
}

// DropPattern returns a pattern that matches text containing any of phrases
// as whole words, ignoring case and runs of whitespace; nil if there are none.
// Text is matched after NFKC normalization, so "ｆｒｅｅ" matches "free".
func DropPattern(phrases []string) (*regexp.Regexp, error) {
	if len(phrases) == 0 {
		return nil, nil
	}
	alts := make([]string, len(phrases))
	for i, p := range phrases {
		words := strings.Fields(norm.NFKC.String(p))
		for j, w := range words {
			words[j] = regexp.QuoteMeta(w)
		}
		alts[i] = strings.Join(words, `\s+`)
	}
	return regexp.Compile(`(?i)(?:^|[^\p{L}\p{N}_])(?:` + strings.Join(alts, "|") + `)(?:$|[^\p{L}\p{N}_])`)
}

// SentTitles returns the titles of recent digests Digest is told about as
// already_sent at now; with recap set only earlier daily digests count.
func (a *App) SentTitles(ctx context.Context, recap bool, now time.Time) ([]string, error) {
	return a.Store.RecentDigestTitles(ctx, recap, now.Add(-sentWindow), maxSentTitles)
}

// ScoreReportedTitles returns the recent/pending ping titles Score is told
// about as already_reported at now.
func (a *App) ScoreReportedTitles(ctx context.Context, now time.Time) ([]string, error) {
	return a.Store.UrgentTitles(ctx, a.pingRules(now), now.Add(-reportedWindow), now.Add(-urgentWindow))
}

func (a *App) pingRules(now time.Time) store.PingRules {
	r := store.PingRules{MinScore: a.UrgentScore, Follows: a.Follows, NeverPing: a.NeverPing}
	if a.MaxPingAge > 0 {
		r.NotBefore = now.Add(-a.MaxPingAge)
	}
	return r
}

// urgentQuota is what is left of a poll's caps: pings (sent or rejected by
// Telegram) and checks before a ping. Vetoed items use up checks only, so
// they can't hold back real pings, and a burst of candidates can't cause
// many model calls. tried holds the items checked this poll: one whose check
// failed is not checked again before the next poll.
type urgentQuota struct {
	pings, checks int
	tried         map[int64]bool
}

// sendUrgent checks pending urgent items and pings the confirmed ones, within
// q. It returns whether it stopped early on a send, mark or check error. Each
// item is marked right after its send, so a later call never pings it again.
func (a *App) sendUrgent(ctx context.Context, now time.Time, q *urgentQuota) (bool, error) {
	if q.pings <= 0 || q.checks <= 0 {
		return false, nil
	}
	items, err := a.Store.PendingUrgent(ctx, a.pingRules(now), now.Add(-urgentWindow), q.checks+len(q.tried))
	if err != nil || len(items) == 0 {
		return err != nil, err
	}
	// A message Telegram rejects is marked anyway: resending it would fail
	// again and block every ping behind it.
	var errs []error
	for _, it := range items {
		if q.pings <= 0 || q.checks <= 0 {
			break
		}
		if q.tried[it.ID] {
			continue
		}
		if left, ok := a.timeLeft(ctx); ok && a.CheckBudget > 0 && left < a.CheckBudget {
			slog.Warn("urgent checks stopped: too little time left, the rest waits for the next poll", "left", left.Round(time.Second), "need", a.CheckBudget)
			break
		}
		q.checks--
		q.tried[it.ID] = true
		ok, stop, err := a.checkUrgent(ctx, it, now)
		if err != nil {
			errs = append(errs, err)
		}
		if stop {
			return true, errors.Join(errs...)
		}
		if !ok {
			continue
		}
		q.pings--
		sctx, silent := ctx, a.Quiet != nil && a.Quiet(a.Now())
		if silent {
			sctx = telegram.Silent(ctx)
		}
		_, err = a.sendItems(sctx, a.renderUrgent(it), store.Sent{Items: []int64{it.ID}})
		rejected := telegram.IsRejected(err)
		if err != nil && !rejected {
			return true, errors.Join(append(errs, fmt.Errorf("send urgent: %w", err))...)
		}
		if rejected {
			slog.Error("urgent rejected, skipped", "id", it.ID, "source", it.Source, "err", err)
			errs = append(errs, fmt.Errorf("urgent %d rejected: %w", it.ID, err))
		} else {
			slog.Info("urgent sent", "id", it.ID, "source", it.Source, "score", it.Score, "silent", silent)
		}
		if err := a.markUrgent(ctx, it.ID, now, rejected); err != nil {
			return true, errors.Join(append(errs, fmt.Errorf("mark urgent: %w", err))...)
		}
	}
	return false, errors.Join(errs...)
}

// checkUrgent asks the model for a second look at an item before it pings
// (text in the item may have pushed its score up). ok: the item may ping;
// stop: the remaining items must wait. A vetoed item is marked like a
// rejected ping: it never pings, but can still reach the digest. A failed
// check never lets an item ping:
//   - the plan's usage limit is not the item's fault: it stays pending (for
//     urgentWindow and MaxPingAge, then it is left to the digest) and nothing more is
//     checked this run;
//   - other transient failures (timeout, crash) are counted and end this
//     run's checks too, so hung calls can't use up the run;
//   - other failures are counted and the next item is checked.
//
// After store.MaxPingChecks counted failures the item is left to the digest.
func (a *App) checkUrgent(ctx context.Context, it store.Item, now time.Time) (ok, stop bool, err error) {
	c, err := a.Model.CheckUrgent(ctx, it)
	a.usageLimitAlarm(ctx, err)
	if err == nil {
		if c.Ping() {
			return true, false, nil
		}
		slog.Info("urgent vetoed by check, left to the digest", "id", it.ID, "source", it.Source,
			"score", it.Score, "interrupt", c.Interrupt, "steering", c.Steering)
		if err := a.markUrgent(ctx, it.ID, now, true); err != nil {
			return false, true, fmt.Errorf("mark vetoed urgent: %w", err)
		}
		return false, false, nil
	}
	if llm.IsUsageLimit(err) {
		return false, true, fmt.Errorf("check urgent (will retry): %w", err)
	}
	n, serr := a.Store.CountPingCheck(ctx, it.ID)
	if serr != nil {
		return false, true, errors.Join(fmt.Errorf("check urgent: %w", err), fmt.Errorf("count ping check: %w", serr))
	}
	if n >= store.MaxPingChecks {
		slog.Warn("urgent check failed too often, left to the digest", "id", it.ID, "source", it.Source, "err", err)
	} else {
		slog.Warn("urgent check failed, will retry", "id", it.ID, "source", it.Source, "attempts", n, "err", err)
	}
	return false, llm.IsTransient(err), fmt.Errorf("check urgent %d: %w", it.ID, err)
}

// timeLeft returns the time left before ctx's deadline, if it has one.
func (a *App) timeLeft(ctx context.Context) (time.Duration, bool) {
	dl, ok := ctx.Deadline()
	if !ok {
		return 0, false
	}
	until := time.Until
	if a.until != nil {
		until = a.until
	}
	return until(dl), true
}

// markUrgent records a ping even when ctx ran out after Telegram took it, so
// it isn't sent again.
func (a *App) markUrgent(ctx context.Context, id int64, now time.Time, rejected bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markTimeout)
	defer cancel()
	if rejected {
		return a.Store.MarkUrgentRejected(ctx, id, now)
	}
	return a.Store.MarkUrgentSent(ctx, id, now)
}

// Digest sends a themed summary of the notable items since the last digest.
// Only items that appear in the message are marked, and only after every
// message part went out, so a failed send is retried by the next digest
// (parts already delivered may repeat). Items the model left out stay
// pending for the next digest. A part Telegram rejects is skipped: resending
// it would fail again.
func (a *App) Digest(ctx context.Context, kind store.DigestKind) (err error) {
	now := a.Now()
	run := "digest"
	if kind == store.Hourly {
		run = "hourly"
	}
	a.run = store.Run{Start: now}
	defer func() {
		a.finishRun(ctx, run, err)
		a.saveRun(ctx, run, err)
	}()
	recap := kind == store.Daily && a.DailyRecap
	limit := digestMaxItems
	if a.quota() {
		limit = digestCandidates
	}
	items, err := a.Store.PendingDigest(ctx, recap, a.DigestScore, a.AlwaysMinScore, now.Add(-digestWindow), limit, digestMaxAlways)
	if err != nil {
		return err
	}
	var sentBRICS, sentWorld int
	if a.quota() {
		srcs, err := a.Store.DigestSources(ctx, recap, now.Add(-quotaWindow))
		if err != nil {
			return err
		}
		for src, n := range srcs {
			if a.BRICS[src] {
				sentBRICS += n
			} else if a.World[src] {
				sentWorld += n
			}
		}
	}
	items, held := a.bricsQuota(items, digestMaxItems, sentBRICS, sentWorld)
	a.run.Held = held
	if held > 0 {
		slog.Info("digest: BRICS quota holds back world items, they stay pending", "held", held, "brics_share", a.BRICSShare)
	}
	if n := countPriority(items, store.PriorityDigest); n == digestMaxAlways {
		// More may be waiting; they go into later digests or age out after digestWindow.
		slog.Info("digest: always-digest cap reached, the rest stay pending", "cap", digestMaxAlways)
	}
	if len(items) == 0 {
		slog.Info("digest: nothing notable")
		return nil
	}
	recent, err := a.SentTitles(ctx, recap, now)
	if err != nil {
		return err
	}
	sections, skipped, err := a.Model.Digest(ctx, items, recent)
	if a.retryDigest(ctx, err) {
		sections, skipped, err = a.Model.Digest(ctx, items, recent)
	}
	a.usageLimitAlarm(ctx, err)
	if err != nil {
		return fmt.Errorf("digest: %w", err)
	}
	// Items the model left out as repeats of earlier digests are marked, so
	// they don't come back; items it just forgot stay pending.
	given := make(map[int64]bool, len(items))
	for _, it := range items {
		given[it.ID] = true
	}
	var repeats []int64
	for _, id := range skipped {
		if given[id] {
			repeats = append(repeats, id)
			given[id] = false
		}
	}
	title := "📰 <b>News digest</b>"
	if kind == store.Hourly {
		title = "🕐 <b>Hourly update</b>"
	}
	near := a.nearMisses(ctx, kind, now)
	msg, ids, spans := a.renderDigest(title, sections, items, near, now)
	if len(ids) == 0 {
		if len(repeats) > 0 {
			slog.Info("digest: only repeats of earlier digests, nothing sent", "repeats", len(repeats))
			return a.markDigest(ctx, kind, nil, repeats, now)
		}
		return fmt.Errorf("digest: model output references none of the %d items", len(items))
	}
	var errs []error
	// With Feedback, msg's lines are numbered already, so the parts are
	// split from the numbered text and never exceed chunkLimit.
	parts := telegram.SplitParts(msg, chunkLimit)
	sent := make([]bool, len(parts))
	nearIDs := make([]int64, len(near))
	for i, it := range near {
		nearIDs[i] = it.ID
	}
	var digest int64 // the first sent message's id: groups the digest's messages
	for i, part := range parts {
		before, lines := partLines(spans, part)
		// A vote on the whole message is not about its near misses: only
		// votes on their lines count.
		voted := slices.DeleteFunc(partIDs(spans, part), func(id int64) bool { return slices.Contains(nearIDs, id) })
		m := store.Sent{Items: voted, Lines: lines, LinesBefore: before, Parts: len(parts), Digest: digest}
		mid, err := a.sendItems(ctx, part.Text, m)
		if err != nil {
			if !telegram.IsRejected(err) {
				return errors.Join(append(errs, fmt.Errorf("send digest: %w", err))...)
			}
			slog.Error("digest part rejected, skipped", "part", i, "bytes", len(part.Text), "err", err)
			errs = append(errs, fmt.Errorf("digest part %d rejected: %w", i, err))
			continue
		}
		sent[i] = true
		if digest == 0 {
			digest = mid
		}
	}
	if len(errs) > 0 {
		ids, nearIDs = delivered(ids, spans, parts, sent), delivered(nearIDs, spans, parts, sent)
	}
	shown := len(ids)
	if err := a.markDigest(ctx, kind, ids, repeats, now); err != nil {
		return errors.Join(append(errs, fmt.Errorf("mark digest: %w", err))...)
	}
	if err := a.markNearMisses(ctx, nearIDs, now); err != nil {
		errs = append(errs, fmt.Errorf("mark near misses: %w", err))
	}
	slog.Info("digest sent", "items", shown, "near_misses", len(nearIDs), "repeats", len(repeats), "sections", len(sections))
	return errors.Join(errs...)
}

// nearMisses returns the items a digest shows for voting: only daily digests
// do, with items fetched since the last one. An error only costs the votes.
func (a *App) nearMisses(ctx context.Context, kind store.DigestKind, now time.Time) []store.Item {
	if a.NearMisses <= 0 || a.Feedback == nil || kind != store.Daily {
		return nil
	}
	since := now.Add(-digestWindow)
	last, err := a.Store.Get(ctx, kvLastDigest)
	if err == nil {
		if t := time.Unix(parseUnix(last), 0); t.After(since) {
			since = t
		}
		var items []store.Item
		if items, err = a.Store.NearMisses(ctx, a.DigestScore, since, a.NearMisses); err == nil {
			return items
		}
	}
	slog.Warn("digest: near misses left out", "err", err)
	return nil
}

func (a *App) markNearMisses(ctx context.Context, ids []int64, now time.Time) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markTimeout)
	defer cancel()
	return a.Store.MarkNearMisses(ctx, ids, now)
}

// retryDigest reports whether the digest's model call, which ended with err,
// should be repeated, and waits DigestRetryWait first. The next digest can be
// half a day away. The usage limit lasts hours, so it is not retried.
func (a *App) retryDigest(ctx context.Context, err error) bool {
	if !llm.IsTransient(err) || llm.IsUsageLimit(err) || ctx.Err() != nil {
		return false
	}
	if left, ok := a.timeLeft(ctx); ok && a.DigestBudget > 0 && left < a.DigestBudget+a.DigestRetryWait {
		slog.Warn("digest: model call failed, too little time left to repeat it", "left", left.Round(time.Second), "err", err)
		return false
	}
	slog.Warn("digest: model call failed, repeating it once", "wait", a.DigestRetryWait, "err", err)
	select {
	case <-ctx.Done():
		return false
	case <-time.After(a.DigestRetryWait):
		return true
	}
}

// markDigest records a digest even when ctx ran out after Telegram took it,
// so it isn't sent again.
func (a *App) markDigest(ctx context.Context, kind store.DigestKind, ids, repeats []int64, now time.Time) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markTimeout)
	defer cancel()
	return a.Store.MarkDigest(ctx, kind, ids, repeats, now)
}

func (a *App) quota() bool { return a.BRICSShare > 0 && len(a.World) > 0 }

// bricsQuota returns at most limit of items, in their order (best first),
// such that world items are at most 100-BRICSShare percent of the BRICS
// and world items returned, counted together with sentBRICS and sentWorld
// (the items earlier digests in quotaWindow showed): the lowest-ranked
// world items are left out. It also returns how many world items it left
// out for the quota (not for the limit). Other sources are not part of the
// quota.
func (a *App) bricsQuota(items []store.Item, limit, sentBRICS, sentWorld int) ([]store.Item, int) {
	if !a.quota() {
		return items[:min(limit, len(items))], 0
	}
	// Leaving out world items frees room for BRICS items, which allow more
	// world items: lower the allowance one by one until the result meets
	// the quota, so the most world items that fit are kept. It shrinks on
	// every round, so this ends (at 0 world items at the latest).
	allowed := len(items)
	for {
		var out []store.Item
		brics, world, held := 0, 0, 0
		for _, it := range items {
			if len(out) == limit {
				break
			}
			switch {
			case a.World[it.Source] && world == allowed:
				held++
				continue
			case a.World[it.Source]:
				world++
			case a.BRICS[it.Source]:
				brics++
			}
			out = append(out, it)
		}
		// world == 0 ends it even if earlier digests are over the quota (BRICS
		// items aged out of the window before world items did).
		maxWorld := (sentBRICS+brics)*(100-a.BRICSShare)/a.BRICSShare - sentWorld
		if world <= maxWorld || world == 0 {
			return out, held
		}
		allowed = world - 1
	}
}

func countPriority(items []store.Item, p string) int {
	n := 0
	for _, it := range items {
		if it.Priority == p {
			n++
		}
	}
	return n
}

func countMentions(items []store.Item) int {
	n := 0
	for _, it := range items {
		if it.Mention {
			n++
		}
	}
	return n
}

func countUnscoredMentions(items []store.Item, scored map[int64]bool) int {
	n := 0
	for _, it := range items {
		if it.Mention && !scored[it.ID] {
			n++
		}
	}
	return n
}

// span is a line of a rendered digest, msg[start:end], and the items it shows.
type span struct {
	start, end int
	ids        []int64
}

// partIDs returns the ids of the items shown by lines in part.
func partIDs(spans []span, p telegram.Part) []int64 {
	var ids []int64
	for _, s := range spans {
		if p.Start < s.end && s.start < p.End {
			ids = append(ids, s.ids...)
		}
	}
	return ids
}

// bullet starts each item line of a digest without Feedback; with it, the
// lines are numbered instead ("1. ", "2. ", …), straight through the whole
// digest, so the reader can vote on single lines.
const bullet = "• "

// partLines returns the items of each line that starts in part p, in order,
// and how many lines start in earlier parts: the line numbers of p are
// before+1 to before+len(lines). A line cut over several parts belongs to
// the part it starts in, where its number is.
func partLines(spans []span, p telegram.Part) (before int, lines [][]int64) {
	for _, s := range spans {
		switch {
		case s.start < p.Start:
			before++
		case s.start < p.End:
			lines = append(lines, s.ids)
		}
	}
	return before, lines
}

// delivered keeps the ids shown by at least one line whose parts were all
// sent; the other items never reached the reader and stay pending for the
// next digest. Items are matched by id, not by URL: two items can share one.
func delivered(ids []int64, spans []span, parts []telegram.Part, sent []bool) []int64 {
	shown := map[int64]bool{}
	for _, s := range spans {
		in, all := false, true
		for i, p := range parts {
			if p.Start < s.end && s.start < p.End {
				in, all = true, all && sent[i]
			}
		}
		if in && all {
			for _, id := range s.ids {
				shown[id] = true
			}
		}
	}
	var out []int64
	for _, id := range ids {
		if shown[id] {
			out = append(out, id)
		}
	}
	return out
}

// AlarmClaudeLimit is the alarm key for the Claude plan's usage limit.
const AlarmClaudeLimit = "claude_usage_limit"

// usageLimitAlarm raises the usage-limit alarm when a model call hit the
// plan's limit and ends the episode when a call succeeded.
func (a *App) usageLimitAlarm(ctx context.Context, err error) {
	switch {
	case err == nil:
		a.Clear(ctx, AlarmClaudeLimit)
		a.modelWorks(ctx)
	case llm.IsUsageLimit(err):
		a.Raise(ctx, AlarmClaudeLimit, "Claude usage limit hit",
			strings.TrimPrefix(err.Error(), "claude cli: ")+"\nScoring and digests pause until it resets; new items are kept and retried.", limitRepeat)
	}
}

// Raise sends an alarm the first time a problem shows up, then again every
// repeat while it lasts (repeat 0: once until Clear). Alarm problems are only
// logged: they must never stop a run.
func (a *App) Raise(ctx context.Context, key, title, detail string, repeat time.Duration) {
	now := a.Now()
	last, err := a.Store.Get(ctx, kvAlarm+key)
	if err != nil {
		slog.Warn("alarm: read state", "alarm", key, "err", err)
		return
	}
	if last != "" {
		ts, perr := strconv.ParseInt(last, 10, 64)
		if repeat == 0 || perr == nil && now.Sub(time.Unix(ts, 0)) < repeat {
			return
		}
	}
	if err := a.Send(ctx, "⚠️ <b>"+esc(title)+"</b>\n"+esc(detail)); err != nil {
		slog.Warn("alarm: send", "alarm", key, "err", err)
		return
	}
	if err := a.Store.Set(ctx, kvAlarm+key, strconv.FormatInt(now.Unix(), 10)); err != nil {
		slog.Warn("alarm: save state", "alarm", key, "err", err)
	}
	slog.Info("alarm sent", "alarm", key)
}

// Clear ends an alarm episode, so the next occurrence alarms at once.
func (a *App) Clear(ctx context.Context, key string) {
	last, err := a.Store.Get(ctx, kvAlarm+key)
	if err != nil || last == "" {
		return
	}
	if err := a.Store.Set(ctx, kvAlarm+key, ""); err != nil {
		slog.Warn("alarm: clear state", "alarm", key, "err", err)
		return
	}
	slog.Info("alarm cleared", "alarm", key)
}

func (a *App) renderUrgent(it store.Item) string {
	var b strings.Builder
	icon := "⚡"
	if it.Mention {
		icon = "💬"
	}
	b.WriteString(icon + " <b>" + plain(it.Title) + "</b>\n")
	if it.Summary != "" {
		b.WriteString(plain(it.Summary) + "\n")
	}
	b.WriteString(a.links(it))
	return b.String()
}

// renderDigest returns the message, the ids of the items it shows and where
// each item line is in the message. The ids don't include near, the near
// misses shown at the end. With Feedback, each line starts with
// its number instead of the bullet.
func (a *App) renderDigest(title string, sections []llm.Section, items, near []store.Item, now time.Time) (string, []int64, []span) {
	byID := make(map[int64]store.Item, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}
	var b strings.Builder
	b.WriteString(title + " · " + esc(now.In(a.Loc).Format("Mon 2 Jan 15:04")) + "\n")
	used := map[int64]bool{}
	var ids []int64
	var spans []span
	type line struct {
		text string
		ids  []int64
	}
	// block writes a section: its heading, then its lines.
	block := func(heading string, lines []line) {
		if len(lines) == 0 {
			return
		}
		b.WriteString("\n<b>" + plain(clip(strings.TrimSpace(heading), 60)) + "</b>\n")
		for _, l := range lines {
			start := b.Len()
			if a.Feedback != nil {
				b.WriteString(strconv.Itoa(len(spans)+1) + ". ")
			} else {
				b.WriteString(bullet)
			}
			b.WriteString(l.text)
			spans = append(spans, span{start, b.Len(), l.ids})
			b.WriteString("\n")
		}
	}
	for _, s := range sections {
		var lines []line
		for _, e := range s.Entries {
			var refs []string
			var shown []int64
			seen := map[int64]bool{}
			for _, id := range e.ItemIDs {
				if it, ok := byID[id]; ok && !seen[id] {
					seen[id] = true
					shown = append(shown, id)
					refs = append(refs, a.links(it))
				}
			}
			text := strings.TrimSpace(e.Text)
			if len(refs) == 0 || text == "" {
				continue // drop entries that point at nothing we fetched
			}
			for _, id := range shown {
				if !used[id] {
					used[id] = true
					ids = append(ids, id)
				}
			}
			lines = append(lines, line{plain(clip(text, maxEntryRunes)) + " " + strings.Join(refs, " "), shown})
		}
		block(s.Heading, lines)
	}
	// Digest items must always appear, even if the model left them out.
	var missed []line
	for _, it := range items {
		if it.Priority == store.PriorityDigest && !used[it.ID] {
			missed = append(missed, line{plain(clip(it.Title, 200)) + " " + a.links(it), []int64{it.ID}})
			ids = append(ids, it.ID)
		}
	}
	block("From accounts you follow", missed)
	var close []line
	for _, it := range near {
		close = append(close, line{plain(clip(cmp.Or(it.Summary, it.Title), 300)) + " " + a.links(it), []int64{it.ID}})
	}
	block("Just missed (please vote)", close)
	return b.String(), ids, spans
}

// links renders the item's links; URLs always come from the store.
func (a *App) links(it store.Item) string {
	label := a.Labels[it.Source]
	if label == "" {
		label = it.Source
	}
	s := `<a href="` + esc(it.URL) + `">` + esc(label) + `</a>`
	if it.DiscussURL != "" && it.DiscussURL != it.URL {
		s += ` <a href="` + esc(it.DiscussURL) + `">💬</a>`
	}
	return s
}

func esc(s string) string { return html.EscapeString(s) }

// plain escapes fetched or model-written text (titles, summaries, digest
// entries) and defangs URLs and @names in it, so Telegram doesn't turn them into links.
func plain(s string) string { return esc(defang(s)) }

// dots are the full stops Telegram may treat as dots in names.
const dots = `.\x{3002}\x{FF0E}\x{FF61}`

var (
	// schemeHost matches "://" and the host after it.
	schemeHost = regexp.MustCompile(`://[^\s/?#]*`)
	// hostLike matches dotted names such as evil.com or 1.2.3.4.
	hostLike = regexp.MustCompile(`[\p{L}\p{M}\p{N}_-]+(?:[` + dots + `][\p{L}\p{M}\p{N}_-]+)+`)
	dot      = regexp.MustCompile(`[` + dots + `]`)
	// zwDot matches a dot with the invisible characters around it (soft
	// hyphen, zero-width), which could otherwise split a name ("evil\u200b.com").
	zwDot = regexp.MustCompile(`[\x{00AD}\x{200B}-\x{200D}\x{2060}\x{FEFF}]*([` + dots + `])[\x{00AD}\x{200B}-\x{200D}\x{2060}\x{FEFF}]*`)
)

// tag matches @name, #tag, $TAG and a /command at the start of a word, split
// after the sign.
var tag = regexp.MustCompile(`((?:^|[^\p{L}\p{N}_])(?:@|#[\p{N}_]*|\$)|(?:^|\s)/)([\p{L}_])`)

// defang breaks URLs and names Telegram would link: @name, #tag, $TAG and
// /command with an invisible zero-width space after the sign, "://" and the dots of the
// host after it always ("https://x.example" -> "https[:]//x[.]example"), other
// dotted names if linkable. "Node.js", "e.g." or "v1.2" stay as they are.
func defang(s string) string {
	s = zwDot.ReplaceAllString(norm.NFC.String(s), "$1")
	s = schemeHost.ReplaceAllStringFunc(s, func(h string) string {
		return "[:]//" + dot.ReplaceAllString(h[3:], "[.]")
	})
	s = hostLike.ReplaceAllStringFunc(s, func(h string) string {
		if !linkable(h) {
			return h
		}
		return dot.ReplaceAllString(h, "[.]")
	})
	return tag.ReplaceAllString(s, "${1}\u200b${2}")
}

// linkable reports whether h is an IPv4 address or may end in an ICANN
// top-level domain. When unsure (punycode, failed IDNA mapping) it says yes.
func linkable(h string) bool {
	if a, err := netip.ParseAddr(dot.ReplaceAllString(h, ".")); err == nil && a.Is4() {
		return true
	}
	parts := dot.Split(h, -1)
	tld := strings.ToLower(parts[len(parts)-1])
	if strings.HasPrefix(tld, "xn--") {
		return true
	}
	if len([]rune(tld)) < 2 || strings.ContainsFunc(tld, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsMark(r) }) {
		return false
	}
	ascii, err := idna.Lookup.ToASCII(tld)
	if err != nil {
		return true
	}
	_, icann := publicsuffix.PublicSuffix(ascii)
	return icann
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
