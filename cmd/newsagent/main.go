// Command newsagent watches tech news sources and your X timeline and keeps
// you up to date via Telegram.
//
// Usage: newsagent [-config path] poll|digest|hourly
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/al-maisan/newsagent/internal/app"
	"github.com/al-maisan/newsagent/internal/config"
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
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err := run(); err != nil {
		slog.Error("failed", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfgPath := flag.String("config", "/etc/newsagent/config.json", "config file")
	flag.Parse()
	cmd := flag.Arg(0)
	if flag.NArg() != 1 || (cmd != "poll" && cmd != "digest" && cmd != "hourly") {
		return fmt.Errorf("usage: newsagent [-config path] poll|digest|hourly")
	}
	cfg, err := config.Load(*cfgPath, os.Getenv)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	ctx, cancel = context.WithTimeout(ctx, runTimeout)
	defer cancel()

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()
	// Replies are not in the account feeds when excluded, so they get no
	// digest priority there either.
	if cfg.X.Enabled && !cfg.X.ExcludeReplies {
		if err := st.KeepAccountsInDigest(ctx, cfg.X.Accounts); err != nil {
			slog.Warn("keep account mentions in digest", "err", err)
		}
	}

	loc, _ := time.LoadLocation(cfg.Timezone) // validated in config.Load
	for _, f := range cfg.Feeds {
		if strings.HasPrefix(f.URL, "http://") {
			slog.Warn("feed uses plain http: its content can be changed in transit", "feed", f.Name)
		}
	}
	hc := sources.NewClient()
	drop, err := app.DropPattern(cfg.Filter.Drop)
	if err != nil {
		return fmt.Errorf("filter.drop: %w", err)
	}
	tg := &telegram.Client{HTTP: hc, BaseURL: telegram.BaseURL, Token: cfg.Secrets.TelegramToken, ChatID: cfg.Telegram.ChatID}
	a := &app.App{
		Store: st,
		Model: &llm.Claude{
			Path:         cfg.LLM.ClaudePath,
			HomeDir:      cfg.LLM.HomeDir,
			OAuthToken:   cfg.Secrets.ClaudeOAuthToken,
			Model:        cfg.LLM.Model,
			ScoreEffort:  cfg.LLM.ScoreEffort,
			DigestEffort: cfg.LLM.DigestEffort,
			Interests:    cfg.LLM.Interests,
			UrgentScore:  cfg.Thresholds.Urgent,
			DigestScore:  cfg.Thresholds.Digest,
			Examples:     cfg.LLM.Examples,
		},
		Send:          tg.Send,
		Now:           time.Now,
		Loc:           loc,
		MaxAge:        time.Duration(cfg.MaxAge),
		UrgentScore:   cfg.Thresholds.Urgent,
		DigestScore:   cfg.Thresholds.Digest,
		MaxUrgentPoll: cfg.Thresholds.MaxUrgentPoll,
		ScoreBudget:   llm.DefaultTimeout + scoreMargin + checkBudget,
		CheckBudget:   checkBudget,
		ScoreBatch:    cfg.LLM.ScoreBatch,
		Drop:          drop,
		DailyRecap:    !cfg.Digest.EachItemOnce,
		NeverPing:     cfg.Thresholds.NeverPing,
		Bias:          cfg.Thresholds.Bias,
		MaxPingAge:    time.Duration(cfg.Thresholds.MaxPingAge),
		RescoreHN:     cfg.Thresholds.RescoreHNPoints,
		RescoreX:      cfg.Thresholds.RescoreXLikes,
		Labels:        map[string]string{"hn": "HN", "x": "X"},
	}
	if cfg.Telegram.Feedback {
		chat, _ := cfg.FeedbackChatID() // validated in config.Load
		a.Feedback = &app.Feedback{ChatID: chat, SendID: tg.SendID, Updates: tg.Updates, Answer: tg.AnswerCallback, EditKeyboard: tg.EditKeyboard,
			React: tg.React}
		a.Model.(*llm.Claude).Feedback = func(ctx context.Context) ([]string, []string, error) {
			return st.Feedback(ctx, llm.MaxFeedbackTitles)
		}
	}
	// Mentions ping only from accounts the reader follows (or reads).
	if cfg.X.Enabled {
		a.Follows = append(a.Follows, cfg.X.Accounts...)
	}
	if cfg.XSearch.Enabled {
		a.Follows = append(a.Follows, cfg.XSearch.Accounts...)
	}
	if cfg.HN.Enabled {
		hn := &sources.HN{Client: hc, BaseURL: sources.HNBaseURL, TopN: cfg.HN.TopN}
		a.Sources = append(a.Sources, app.Source{Name: "hn", Fetch: noCommit(hn.Fetch)})
	}
	for _, f := range cfg.Feeds {
		feed := &sources.Feed{Client: hc, Name: f.Name, URL: f.URL}
		if h := f.PrivateHost(); h != "" {
			// Own client: no other feed can redirect to this private host.
			feed.Client = sources.NewClient(h)
		}
		a.Sources = append(a.Sources, app.Source{Name: f.Name, Fetch: noCommit(feed.Fetch)})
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
		}
		a.Sources = append(a.Sources, app.Source{Name: "x", Fetch: withProgress(st, x.Fetch)})
	}

	if cfg.XSearch.Enabled {
		xs := &sources.XSearch{
			Client:         hc,
			BaseURL:        sources.XSearchBaseURL,
			Key:            cfg.Secrets.TwitterAPIKey,
			Accounts:       cfg.XSearch.Accounts,
			AlwaysDigest:   cfg.XSearch.AlwaysDigest,
			ExcludeReplies: cfg.XSearch.ExcludeReplies,
			IncludeReposts: cfg.XSearch.IncludeReposts,
			MinInterval:    time.Duration(cfg.XSearch.MinInterval),
			MaxPerDay:      cfg.XSearch.MaxPerDay,
			Pause:          6 * time.Second, // free tier: 1 request per 5 s
			Alarms:         a,
		}
		a.Sources = append(a.Sources, app.Source{Name: "xsearch", Fetch: withProgress(st, xs.Fetch)})
	}

	switch cmd {
	case "poll":
		return a.Poll(ctx)
	case "hourly":
		return a.Digest(ctx, store.Hourly)
	}
	return a.Digest(ctx, store.Daily)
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
func withProgress(kv sources.KV, f func(context.Context, sources.KV, time.Time) ([]store.Item, sources.Progress, error)) fetchFunc {
	return func(ctx context.Context) ([]store.Item, func(context.Context) error, error) {
		items, p, err := f(ctx, kv, time.Now())
		return items, func(ctx context.Context) error { return p.Save(ctx, kv) }, err
	}
}
