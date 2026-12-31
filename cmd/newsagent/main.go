// Command newsagent watches tech news sources and your X timeline and keeps
// you up to date via Telegram.
//
// Usage: newsagent [-config path] [-days n] poll|digest|hourly|feedback|backup|eval|watchdog|status|stats|check
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/al-maisan/newsagent/internal/app"
	"github.com/al-maisan/newsagent/internal/config"
	"github.com/al-maisan/newsagent/internal/eval"
	"github.com/al-maisan/newsagent/internal/llm"
	"github.com/al-maisan/newsagent/internal/sources"
	"github.com/al-maisan/newsagent/internal/store"
	"github.com/al-maisan/newsagent/internal/telegram"
)

// runTimeout bounds one run. A scoring batch starts only while a full CLI
// call, scoreMargin and checkBudget (pings, pruning) still fit. A check
// before a ping starts only while checkBudget is left: the check, then
// checkMargin for the ping itself (30s HTTP timeout, plus up to 60s on a
// 429) and pruning.
const (
	runTimeout  = 14 * time.Minute
	scoreMargin = time.Minute
	checkMargin = 90 * time.Second
	checkBudget = llm.CheckTimeout + checkMargin
	scoreBudget = llm.DefaultTimeout + scoreMargin + checkBudget
	// fetchTimeout leaves a minute for storing the items before a scoring
	// batch must have started.
	fetchTimeout = runTimeout - scoreBudget - time.Minute
	// digestMargin is left after a digest's model call for sending its parts.
	digestMargin = 2 * time.Minute
)

// feedbackTimeout bounds one feedback run. It runs every minute, so it ends
// well within the minute and TimeoutStartSec (55s) of
// newsagent-feedback.service; votes it could not confirm in time come back
// in the next run.
const feedbackTimeout = 45 * time.Second

// watchdogTimeout bounds one watchdog run: it only checks run status and may
// send up to two Telegram alarms.
const watchdogTimeout = 2 * time.Minute

// maxStatsDays: older items are deleted, except undated ones.
const maxStatsDays = int(store.Retention / (24 * time.Hour))

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err := run(os.Args[1:], os.Getenv, telegram.BaseURL, nil); err != nil {
		slog.Error("failed", "err", err)
		os.Exit(1)
	}
}

// run runs the command in args. Telegram is reached at tgURL, with tgHTTP
// (nil: the client the sources use).
func run(args []string, getenv func(string) string, tgURL string, tgHTTP *http.Client) error {
	fs := flag.NewFlagSet("newsagent", flag.ContinueOnError)
	cfgPath := fs.String("config", "/etc/newsagent/config.json", "config file")
	days := fs.Int("days", maxStatsDays, "days shown by stats")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cmd := fs.Arg(0)
	if fs.NArg() != 1 || !slices.Contains([]string{"poll", "digest", "hourly", "feedback", "backup", "eval", "watchdog", "status", "stats", "check"}, cmd) {
		return fmt.Errorf("usage: newsagent [-config path] [-days n] poll|digest|hourly|feedback|backup|eval|watchdog|status|stats|check")
	}
	if *days < 1 || *days > maxStatsDays {
		return fmt.Errorf("-days must be 1..%d (items are kept for %d days)", maxStatsDays, maxStatsDays)
	}
	cfg, err := config.Load(*cfgPath, getenv)
	if err != nil {
		return err
	}
	if cmd == "check" {
		// Only the config and secrets: no database, no network.
		slog.Info("config OK", "path", *cfgPath, "feeds", len(cfg.Feeds))
		return nil
	}
	timeout := runTimeout
	if cmd == "feedback" {
		if !cfg.Telegram.Feedback {
			return nil // no votes to read: no Telegram call, no database
		}
		timeout = feedbackTimeout
	}
	if cmd == "eval" {
		timeout = 60 * time.Minute // offline replay can need several scoring batches
	}
	if cmd == "watchdog" {
		timeout = watchdogTimeout
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	ctx, cancel = context.WithTimeout(ctx, timeout)
	defer cancel()

	if cmd == "backup" {
		if err := os.MkdirAll(cfg.BackupDir, 0o700); err != nil {
			return fmt.Errorf("backup dir: %w", err)
		}
		st, err := store.OpenContext(ctx, cfg.DBPath)
		if err != nil {
			return err
		}
		defer st.Close()
		dst := filepath.Join(cfg.BackupDir, "newsagent-backup-"+time.Now().UTC().Format("20060102-150405")+".db")
		if _, err := os.Stat(dst); err == nil {
			dst = strings.TrimSuffix(dst, ".db") + "-" + fmt.Sprint(time.Now().UnixNano()) + ".db"
		}
		if err := st.Backup(ctx, dst); err != nil {
			return fmt.Errorf("backup: %w", err)
		}
		slog.Info("backup written", "path", dst)
		if err := pruneBackups(cfg.BackupDir, filepath.Base(dst), cfg.BackupKeep); err != nil {
			return fmt.Errorf("backup written, but deleting old ones failed: %w", err)
		}
		return nil
	}

	st, err := store.OpenContext(ctx, cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if cmd == "poll" {
		if err := st.QuickCheck(ctx); err != nil {
			return err
		}
	}
	hc := sources.NewClient()
	tg := &telegram.Client{HTTP: cmp.Or(tgHTTP, hc), BaseURL: tgURL, Token: cfg.Secrets.TelegramToken, ChatID: cfg.Telegram.ChatID}
	var fb *app.Feedback
	if cfg.Telegram.Feedback {
		chat, _ := cfg.FeedbackChatID() // validated in config.Load
		fb = &app.Feedback{ChatID: chat, SendID: tg.SendID, Updates: tg.Updates, Answer: tg.AnswerCallback, EditKeyboard: tg.EditKeyboard,
			React: tg.React}
	}
	if cmd == "feedback" {
		// Only votes: the only reader of the bot's updates.
		a := &app.App{Store: st, Now: time.Now, Feedback: fb}
		return a.ReadFeedback(ctx)
	}
	if cmd == "watchdog" {
		// Independent of poll/digest timers: detects when they stop running.
		a := &app.App{Store: st, Send: tg.Send, Now: time.Now,
			PollAfter: time.Duration(cfg.Alarms.PollAfter), DigestAfter: time.Duration(cfg.Alarms.DigestAfter)}
		return a.Watchdog(ctx)
	}
	loc, _ := time.LoadLocation(cfg.Timezone) // validated in config.Load
	var accounts []string                     // all X accounts read
	if cfg.X.Enabled {
		accounts = append(accounts, cfg.X.Accounts...)
	}
	if cfg.XSearch.Enabled {
		accounts = append(accounts, cfg.XSearch.Accounts...)
	}
	if cmd == "stats" {
		a := &app.App{Store: st, Now: time.Now, Loc: loc, DigestScore: cfg.Thresholds.Digest, UrgentScore: cfg.Thresholds.Urgent}
		var names []string // as in store.Item.Source
		if cfg.HN.Enabled {
			names = append(names, "hn")
		}
		if cfg.X.Enabled || cfg.XSearch.Enabled {
			names = append(names, "x")
		}
		for _, f := range cfg.Feeds {
			names = append(names, f.Name)
		}
		out, err := a.Stats(ctx, *days, names, accounts)
		if err != nil {
			return err
		}
		fmt.Print(out)
		return nil
	}
	// Replies are not in the account feeds when excluded, so they get no
	// digest priority there either.
	if cfg.X.Enabled && !cfg.X.ExcludeReplies {
		if err := st.KeepAccountsInDigest(ctx, cfg.X.Accounts); err != nil {
			slog.Warn("keep account mentions in digest", "err", err)
		}
	}

	for _, f := range cfg.Feeds {
		if strings.HasPrefix(f.URL, "http://") {
			slog.Warn("feed uses plain http: its content can be changed in transit", "feed", f.Name)
		}
	}
	drop, err := app.DropPattern(cfg.Filter.Drop)
	if err != nil {
		return fmt.Errorf("filter.drop: %w", err)
	}
	claude := &llm.Claude{
		Path:         cfg.LLM.ClaudePath,
		HomeDir:      cfg.LLM.HomeDir,
		OAuthToken:   cfg.Secrets.ClaudeOAuthToken,
		Model:        cfg.LLM.Model,
		ScoreModel:   cfg.LLM.ScoreModel,
		ScoreEffort:  cfg.LLM.ScoreEffort,
		DigestEffort: cfg.LLM.DigestEffort,
		Interests:    cfg.LLM.Interests,
		UrgentScore:  cfg.Thresholds.Urgent,
		DigestScore:  cfg.Thresholds.Digest,
		Examples:     cfg.LLM.Examples,
	}
	a := &app.App{
		Store:            st,
		Model:            claude,
		Send:             tg.Send,
		Now:              time.Now,
		Loc:              loc,
		MaxAge:           time.Duration(cfg.MaxAge),
		UrgentScore:      cfg.Thresholds.Urgent,
		DigestScore:      cfg.Thresholds.Digest,
		MaxUrgentPoll:    cfg.Thresholds.MaxUrgentPoll,
		FetchTimeout:     fetchTimeout,
		ScoreBudget:      scoreBudget,
		CheckBudget:      checkBudget,
		DigestBudget:     llm.DefaultTimeout + digestMargin,
		DigestRetryWait:  30 * time.Second,
		ScoreBatch:       cfg.LLM.ScoreBatch,
		Drop:             drop,
		DailyRecap:       !cfg.Digest.EachItemOnce,
		NeverPing:        cfg.Thresholds.NeverPing,
		Bias:             cfg.Thresholds.Bias,
		MaxPingAge:       time.Duration(cfg.Thresholds.MaxPingAge),
		RescoreHN:        cfg.Thresholds.RescoreHNPoints,
		RescoreX:         cfg.Thresholds.RescoreXLikes,
		Labels:           map[string]string{"hn": "HN", "x": "X"},
		Feedback:         fb,
		BRICSShare:       cfg.Digest.BRICSShare,
		NearMisses:       cfg.Digest.NearMisses,
		AlwaysMinScore:   cfg.Digest.AlwaysMinScore,
		BRICS:            map[string]bool{},
		World:            map[string]bool{},
		PollAfter:        time.Duration(cfg.Alarms.PollAfter),
		DigestAfter:      time.Duration(cfg.Alarms.DigestAfter),
		SourceFailures:   cfg.Alarms.SourceFailures,
		QuietAfter:       time.Duration(cfg.Alarms.QuietAfter),
		XMaxPerDay:       cfg.X.MaxPerDay,
		XSearchMaxPerDay: cfg.XSearch.MaxPerDay,
	}
	claude.OnCall = a.RecordCall
	if q := cfg.Thresholds.QuietHours; q != (config.QuietHours{}) {
		a.Quiet = func(t time.Time) bool { return q.Contains(t.In(loc)) }
	}
	if cfg.Alarms.HeartbeatURL != "" {
		url := cfg.Alarms.HeartbeatURL
		a.Heartbeat = func(ctx context.Context) error {
			return heartbeat(ctx, hc, url)
		}
	}
	for _, f := range cfg.Feeds {
		switch f.Region {
		case config.RegionBRICS:
			a.BRICS[f.Name] = true
		case config.RegionWorld:
			a.World[f.Name] = true
		}
	}
	if fb != nil {
		claude.Feedback = func(ctx context.Context) ([]string, []string, error) {
			return st.Feedback(ctx, llm.MaxFeedbackTitles)
		}
	}
	a.Follows = accounts // mentions ping only from accounts the reader follows (or reads)
	if cfg.HN.Enabled {
		hn := &sources.HN{Client: hc, BaseURL: sources.HNBaseURL, TopN: cfg.HN.TopN}
		a.Sources = append(a.Sources, app.Source{Name: "hn", Fetch: noCommit(hn.Fetch)})
		a.Watch = append(a.Watch, app.Watch{Name: "hn", Items: store.Origin{Source: "hn"}, Source: "hn"})
	}
	for _, f := range cfg.Feeds {
		feed := &sources.Feed{Client: hc, Name: f.Name, URL: f.URL}
		if h := f.PrivateHost(); h != "" {
			// Own client: no other feed can redirect to this private host.
			feed.Client = sources.NewClient(h)
		}
		a.Sources = append(a.Sources, app.Source{Name: f.Name, Fetch: noCommit(feed.Fetch)})
		a.Watch = append(a.Watch, app.Watch{Name: f.Name, Items: store.Origin{Source: f.Name}, Source: f.Name})
	}
	if cfg.X.Enabled {
		s := cfg.Secrets
		x := &sources.X{
			Client:         hc,
			BaseURL:        sources.XBaseURL,
			Auth:           sources.OAuth1{ConsumerKey: s.XConsumerKey, ConsumerSecret: s.XConsumerSecret, Token: s.XAccessToken, TokenSecret: s.XAccessSecret},
			MaxPerPoll:     cfg.X.MaxPerPoll,
			MaxPerDay:      cfg.X.MaxPerDay,
			MinInterval:    time.Duration(cfg.X.MinInterval),
			ExcludeReplies: cfg.X.ExcludeReplies,
			HomeTimeline:   cfg.X.HomeTimeline,
			Mentions:       cfg.X.Mentions,
			Accounts:       cfg.X.Accounts,
			Alarms:         a,
			Feeds:          noteFeeds(a, "x"),
		}
		a.Sources = append(a.Sources, app.Source{Name: "x", Fetch: withProgress(st, x.Fetch)})
		for _, acc := range cfg.X.Accounts {
			a.Watch = append(a.Watch, watchAccount(acc, "x", "accounts"))
		}
	}

	if cfg.XSearch.Enabled {
		xc := sources.NewClient()
		xc.Timeout = sources.XSearchTimeout
		xs := &sources.XSearch{
			Client:         xc,
			BaseURL:        sources.XSearchBaseURL,
			Key:            cfg.Secrets.SocialDataKey,
			Accounts:       cfg.XSearch.Accounts,
			AlwaysDigest:   cfg.XSearch.AlwaysDigest,
			ExcludeReplies: cfg.XSearch.ExcludeReplies,
			IncludeReposts: cfg.XSearch.IncludeReposts,
			MinInterval:    time.Duration(cfg.XSearch.MinInterval),
			MaxPerDay:      cfg.XSearch.MaxPerDay,
			MaxArticles:    cfg.XSearch.MaxArticles,
			StoredText: func(ctx context.Context, id string) (string, bool, error) {
				return st.ItemText(ctx, "x", id)
			},
			Alarms: a,
			Feeds:  noteFeeds(a, "xsearch"),
		}
		a.Sources = append(a.Sources, app.Source{Name: "xsearch", Fetch: withProgress(st, xs.Fetch)})
		searches := xs.Searches()
		for _, acc := range cfg.XSearch.Accounts {
			a.Watch = append(a.Watch, watchAccount(acc, "xsearch", searches[strings.ToLower(acc)]))
		}
	}

	switch cmd {
	case "poll":
		return a.Poll(ctx)
	case "hourly":
		return a.Digest(ctx, store.Hourly)
	case "eval":
		now := time.Now()
		var usage eval.Usage
		// Separate from production scoring: no reader_feedback (the eval
		// items and votes are the labels being measured), fixed replay clock.
		evalClaude := *claude
		evalClaude.Feedback = nil
		evalClaude.OnCall = usage.Record
		evalClaude.Now = func() time.Time { return now }
		items, err := st.EvalItems(ctx, 200)
		if err != nil {
			return fmt.Errorf("eval items: %w", err)
		}
		reported, err := a.ScoreReportedTitles(ctx, now)
		if err != nil {
			return fmt.Errorf("eval reported titles: %w", err)
		}
		sent, err := a.SentTitles(ctx, false, now)
		if err != nil {
			return fmt.Errorf("eval sent titles: %w", err)
		}
		rep, err := eval.Run(ctx, &evalClaude, items, eval.Options{
			Batch:          cfg.LLM.ScoreBatch,
			UrgentScore:    cfg.Thresholds.Urgent,
			DigestScore:    cfg.Thresholds.Digest,
			AlwaysMinScore: cfg.Digest.AlwaysMinScore,
			Bias:           cfg.Thresholds.Bias,
			Reported:       reported,
			Sent:           sent,
			Now:            now,
			Usage:          &usage,
		})
		if err != nil {
			return err
		}
		fmt.Print(rep.String())
		return nil
	case "status":
		out, err := a.Status(ctx)
		if err != nil {
			return err
		}
		fmt.Print(out)
		return nil
	}
	return a.Digest(ctx, store.Daily)
}

// heartbeat requests a heartbeat URL without putting the URL (which often
// contains a secret token) into the returned error.
func heartbeat(ctx context.Context, client *http.Client, rawURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return errors.New("heartbeat: build request failed")
	}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("heartbeat: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("heartbeat: URL answered %d", resp.StatusCode)
	}
	return nil
}

// detachedKV is a KV whose calls go on after their context ended, for at
// most kvTimeout.
type detachedKV struct{ kv sources.KV }

const kvTimeout = 10 * time.Second

func (d detachedKV) Get(ctx context.Context, key string) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), kvTimeout)
	defer cancel()
	return d.kv.Get(ctx, key)
}

func (d detachedKV) Set(ctx context.Context, key, value string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), kvTimeout)
	defer cancel()
	return d.kv.Set(ctx, key, value)
}

func (d detachedKV) DeleteBefore(ctx context.Context, prefix, bound string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), kvTimeout)
	defer cancel()
	return d.kv.DeleteBefore(ctx, prefix, bound)
}

// watchAccount watches the posts of an X account read by part of source.
func watchAccount(account, source, part string) app.Watch {
	return app.Watch{Name: "@" + account, Items: store.Origin{Source: "x", Author: strings.ToLower(account)}, Source: source, Part: part}
}

func noteFeeds(a *app.App, source string) sources.Feeds {
	return func(ctx context.Context, outcomes map[string]error) { a.NoteFeeds(ctx, source, outcomes) }
}

// backupName matches the names newsagent backup gives its files.
var backupName = regexp.MustCompile(`^newsagent-backup-[0-9]{8}-[0-9]{6}(-[0-9]+)?\.db$`)

// pruneBackups deletes the oldest backups in dir (by the time in their name)
// so that keep are left, newest included (0: all are kept). It never deletes
// newest, the backup just written, or any other kind of file.
func pruneBackups(dir, newest string, keep int) error {
	if keep <= 0 {
		return nil
	}
	entries, err := os.ReadDir(dir) // sorted by name: oldest first
	if err != nil {
		return err
	}
	var old []string
	for _, e := range entries {
		if e.Type().IsRegular() && backupName.MatchString(e.Name()) && e.Name() != newest {
			old = append(old, e.Name())
		}
	}
	var errs []error
	for _, name := range old[:max(0, len(old)-(keep-1))] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			errs = append(errs, err)
			continue
		}
		slog.Info("old backup deleted", "file", name)
	}
	return errors.Join(errs...)
}

type fetchFunc = func(context.Context) ([]store.Item, func(context.Context) error, error)

// noCommit adapts a source without a read position.
func noCommit(f func(context.Context) ([]store.Item, error)) fetchFunc {
	return func(ctx context.Context) ([]store.Item, func(context.Context) error, error) {
		items, err := f(ctx)
		return items, nil, err
	}
}

// withProgress adapts a source that returns its read position; the app saves
// it to kv after storing the items.
// Its read counters are saved even when the fetch deadline has passed: the
// posts are billed.
func withProgress(kv sources.KV, f func(context.Context, sources.KV, time.Time) ([]store.Item, sources.Progress, error)) fetchFunc {
	return func(ctx context.Context) ([]store.Item, func(context.Context) error, error) {
		items, p, err := f(ctx, detachedKV{kv}, time.Now())
		return items, func(ctx context.Context) error { return p.Save(ctx, kv) }, err
	}
}
