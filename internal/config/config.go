// Package config loads the JSON config file and secrets from the environment.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/al-maisan/newsagent/internal/llm"
	"github.com/al-maisan/newsagent/internal/store"
)

// Duration is a time.Duration that reads from JSON strings like "30m".
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"30m\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// Feed is one RSS/Atom source.
type Feed struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	// Private lets newsagent connect to this feed's host on a private
	// address (LAN, tailnet). Its DNS is then trusted: only set it for
	// hosts you control.
	Private bool `json:"private"`
	// Region puts the feed into the digest's BRICS quota: RegionBRICS or
	// RegionWorld; "" (default): not part of it.
	Region string `json:"region"`
}

// Feed regions for the digest's BRICS quota (see digest.brics_share).
const (
	RegionBRICS = "brics"
	RegionWorld = "world"
)

// PrivateHost returns the host this feed may reach on a private address, or
// "": the host of a feed marked private, or an IP literal (no DNS, so nothing
// to rebind). The exemption applies to this feed's requests only.
func (f Feed) PrivateHost() string {
	u, err := url.Parse(f.URL)
	if err != nil {
		return ""
	}
	if h := u.Hostname(); f.Private || net.ParseIP(h) != nil {
		return h
	}
	return ""
}

// Config is the newsagent configuration.
type Config struct {
	DBPath    string `json:"db_path"`
	BackupDir string `json:"backup_dir"` // where newsagent backup writes snapshots
	// BackupKeep is how many backups newsagent backup keeps (0: all).
	BackupKeep int      `json:"backup_keep"`
	MaxAge     Duration `json:"max_age"`  // ignore items published earlier than this
	Timezone   string   `json:"timezone"` // for times shown in messages
	Feeds      []Feed   `json:"feeds"`
	HN         struct {
		Enabled bool `json:"enabled"`
		TopN    int  `json:"top_n"`
	} `json:"hn"`
	X struct {
		Enabled        bool     `json:"enabled"`
		MaxPerPoll     int      `json:"max_posts_per_poll"`
		MaxPerDay      int      `json:"max_posts_per_day"`
		MinInterval    Duration `json:"min_interval"`
		ExcludeReplies bool     `json:"exclude_replies"`
		HomeTimeline   bool     `json:"home_timeline"`
		Mentions       bool     `json:"mentions"`
		Accounts       []string `json:"accounts"`
	} `json:"x"`
	// XSearch reads X accounts through SocialData (unofficial, billed per
	// post returned) instead of the official X API.
	XSearch struct {
		Enabled        bool     `json:"enabled"`
		Accounts       []string `json:"accounts"`
		AlwaysDigest   []string `json:"always_digest"` // subset of accounts, like x.accounts
		ExcludeReplies bool     `json:"exclude_replies"`
		IncludeReposts bool     `json:"include_reposts"`
		MinInterval    Duration `json:"min_interval"`
		MaxPerDay      int      `json:"max_posts_per_day"`
		MaxArticles    int      `json:"max_articles_per_day"` // 0: articles are not read
	} `json:"xsearch"`
	LLM struct {
		ClaudePath   string `json:"claude_path"`
		HomeDir      string `json:"home_dir"`
		Model        string `json:"model"`
		ScoreModel   string `json:"score_model"` // for scoring only; empty: model
		ScoreEffort  string `json:"score_effort"`
		DigestEffort string `json:"digest_effort"`
		Interests    string `json:"interests"`
		// Examples calibrate scoring: past titles with the score wanted,
		// on the model's scale (before thresholds.bias).
		Examples   []llm.Example `json:"examples"`
		ScoreBatch int           `json:"score_batch"` // items per scoring call
	} `json:"llm"`
	Filter struct {
		// Drop are words or phrases (any case) whose items are left out of
		// scoring, to save plan usage on obvious noise. Never applies to
		// mentions or to posts that always go into the digest.
		Drop []string `json:"drop"`
	} `json:"filter"`
	Digest struct {
		// EachItemOnce: every item appears in one message only. Off, the
		// daily digests also repeat what hourly updates showed.
		EachItemOnce bool `json:"each_item_once"`
		// BRICSShare is the minimum percent of BRICS items among the
		// regional items (feeds with a region) of each digest: world items
		// over the rest stay pending. Applies only if a feed is in the
		// world region.
		BRICSShare int `json:"brics_share"`
		// NearMisses is how many items that scored just below
		// thresholds.digest a daily digest shows for voting (0: none).
		NearMisses int `json:"near_misses"`
		// AlwaysMinScore is the score posts of x.accounts and
		// xsearch.always_digest need to reach a digest (0: none).
		AlwaysMinScore int `json:"always_min_score"`
	} `json:"digest"`
	Thresholds struct {
		Urgent        int `json:"urgent"`
		Digest        int `json:"digest"`
		MaxUrgentPoll int `json:"max_urgent_per_poll"`
		// NeverPing are sources ("hn", "x" or a feed name) whose items
		// reach the digest but never ping.
		NeverPing []string `json:"never_ping"`
		// Bias maps sources ("hn", "x" or a feed name) to -2..2, added to
		// the model's scores of their items (not mentions).
		Bias map[string]int `json:"bias"`
		// MaxPingAge: items published (undated: fetched) longer ago never
		// ping; they can still reach the digest.
		MaxPingAge Duration `json:"max_ping_age"`
		// An item that scored below Digest is scored once more when, at a
		// later fetch, its HN points or X likes reach these (0: off). A
		// re-scored item can reach the digest but never pings.
		RescoreHNPoints int `json:"rescore_hn_points"`
		RescoreXLikes   int `json:"rescore_x_likes"`
		// QuietHours: pings sent in this time arrive without a sound.
		QuietHours QuietHours `json:"quiet_hours"`
	} `json:"thresholds"`
	Telegram struct {
		ChatID string `json:"chat_id"`
		// Feedback reads the reader's 👍/👎 reactions and /good, /bad
		// replies with getUpdates (newsagent feedback). Only one program
		// may read a bot's updates: enable it only for a bot token
		// newsagent uses alone.
		Feedback bool `json:"feedback"`
	} `json:"telegram"`
	Alarms struct {
		// PollAfter and DigestAfter alarm when no poll / digest succeeded
		// for this long (0: off). SourceFailures alarms when a source's
		// fetch fails this many times in a row (0: off).
		PollAfter      Duration `json:"poll_after"`
		DigestAfter    Duration `json:"digest_after"`
		SourceFailures int      `json:"source_failures"`
		// QuietAfter warns about a feed or X account that used to bring items
		// regularly and has brought none for this long, or for three times
		// its longest gap if that is more (0: off).
		QuietAfter Duration `json:"quiet_after"`
		// HeartbeatURL, if set, is requested after every successful poll or
		// digest for external host-down monitoring.
		HeartbeatURL string `json:"heartbeat_url"`
	} `json:"alarms"`

	Secrets Secrets `json:"-"`
}

// QuietHours is a daily time range in Config.Timezone, From included and To
// not; it may span midnight. Both empty: off.
type QuietHours struct {
	From string `json:"from"` // "HH:MM"
	To   string `json:"to"`
}

func (q QuietHours) valid() bool {
	if q == (QuietHours{}) {
		return true
	}
	from, ferr := time.Parse("15:04", q.From)
	to, terr := time.Parse("15:04", q.To)
	return ferr == nil && terr == nil && !from.Equal(to)
}

// Contains reports whether t's clock time, in t's location, is in the range.
func (q QuietHours) Contains(t time.Time) bool {
	from, ferr := time.Parse("15:04", q.From)
	to, terr := time.Parse("15:04", q.To)
	if ferr != nil || terr != nil {
		return false
	}
	m := func(t time.Time) int { return t.Hour()*60 + t.Minute() }
	f, e, n := m(from), m(to), m(t)
	if f < e {
		return f <= n && n < e
	}
	return n >= f || n < e
}

// FeedbackChatID returns telegram.chat_id as the id of a private chat,
// which is the reader's user id and always positive.
func (c *Config) FeedbackChatID() (int64, error) {
	id, err := strconv.ParseInt(c.Telegram.ChatID, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("telegram.chat_id %q is not a private chat id", c.Telegram.ChatID)
	}
	return id, nil
}

// Secrets come from the environment only, never from the config file.
type Secrets struct {
	ClaudeOAuthToken string
	TelegramToken    string
	XConsumerKey     string
	XConsumerSecret  string
	XAccessToken     string
	XAccessSecret    string
	SocialDataKey    string // SocialData, for xsearch
}

var xUsername = regexp.MustCompile(`^[A-Za-z0-9_]{1,15}$`)

// chatID is a Telegram chat id: a number (negative for groups) or a public
// channel's @username.
var chatID = regexp.MustCompile(`^(-?[0-9]{1,20}|@[A-Za-z0-9_]{5,32})$`)

// MaxBias bounds thresholds.bias, so a source can be nudged, not
// rescored.
const MaxBias = 2
const maxDrop = 200 // filter.drop entries

var efforts = map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": true}

// Load reads path, applies defaults, reads secrets and validates everything.
func Load(path string, getenv func(string) string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	c := &Config{}
	c.DBPath = "/var/lib/newsagent/newsagent.db"
	c.MaxAge = Duration(48 * time.Hour)
	c.Timezone = "UTC"
	c.HN.TopN = 30
	c.X.MaxPerPoll = 25
	c.X.MaxPerDay = 200
	c.X.MinInterval = Duration(time.Hour)
	c.X.HomeTimeline = true
	c.XSearch.MinInterval = Duration(15 * time.Minute)
	c.XSearch.MaxPerDay = 2000
	c.XSearch.MaxArticles = 50
	c.XSearch.IncludeReposts = true
	c.LLM.ClaudePath = "claude"
	c.LLM.HomeDir = "/var/lib/newsagent"
	c.LLM.Model = "claude-opus-5-5"
	c.LLM.ScoreEffort = "low"
	c.LLM.DigestEffort = "medium"
	c.LLM.ScoreBatch = 25
	c.Digest.EachItemOnce = true
	c.Digest.BRICSShare = 70
	c.Thresholds.Urgent = 9
	c.Thresholds.Digest = 6
	c.Thresholds.MaxUrgentPoll = 3
	c.Thresholds.MaxPingAge = Duration(12 * time.Hour)
	c.Thresholds.RescoreHNPoints = 200
	c.Alarms.PollAfter = Duration(time.Hour)
	c.Alarms.DigestAfter = Duration(26 * time.Hour)
	c.Alarms.SourceFailures = 3
	c.Alarms.QuietAfter = Duration(72 * time.Hour)

	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if c.BackupDir == "" {
		abs, err := filepath.Abs(c.DBPath)
		if err != nil {
			return nil, fmt.Errorf("db_path: %w", err)
		}
		c.BackupDir = store.BackupDir(abs)
	}
	c.Secrets = Secrets{
		ClaudeOAuthToken: getenv("CLAUDE_CODE_OAUTH_TOKEN"),
		TelegramToken:    getenv("TELEGRAM_BOT_TOKEN"),
		XConsumerKey:     getenv("X_CONSUMER_KEY"),
		XConsumerSecret:  getenv("X_CONSUMER_SECRET"),
		XAccessToken:     getenv("X_ACCESS_TOKEN"),
		XAccessSecret:    getenv("X_ACCESS_TOKEN_SECRET"),
		SocialDataKey:    getenv("SOCIALDATA_API_KEY"),
	}
	return c, c.validate()
}

func (c *Config) validate() error {
	var errs []error
	check := func(ok bool, msg string) {
		if !ok {
			errs = append(errs, errors.New(msg))
		}
	}
	check(c.DBPath != "", "db_path is empty")
	check(filepath.IsAbs(c.BackupDir), "backup_dir must be an absolute path")
	if c.DBPath != "" {
		dbDir, err := filepath.Abs(filepath.Dir(c.DBPath))
		if err != nil {
			errs = append(errs, fmt.Errorf("db_path: %w", err))
		} else {
			rel, err := filepath.Rel(dbDir, filepath.Clean(c.BackupDir))
			check(err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)),
				fmt.Sprintf("backup_dir must be inside the database directory %q", dbDir))
		}
	}
	check(c.BackupKeep >= 0, "backup_keep must be >= 0 (0: keep all)")
	check(c.MaxAge > 0 && time.Duration(c.MaxAge) < store.Retention,
		fmt.Sprintf("max_age must be > 0 and < %s (items are pruned after that)", store.Retention))
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		errs = append(errs, fmt.Errorf("timezone: %w", err))
	}
	if c.HN.Enabled {
		check(c.HN.TopN > 0 && c.HN.TopN <= 500, "hn.top_n must be 1..500")
	}
	names := map[string]bool{"hn": true, "x": true}
	regions := map[string]int{}
	for _, f := range c.Feeds {
		check(f.Name != "" && !names[f.Name], fmt.Sprintf("feed name %q is empty or not unique", f.Name))
		check(strings.HasPrefix(f.URL, "https://") || strings.HasPrefix(f.URL, "http://"), fmt.Sprintf("feed %q: url must be http(s)", f.Name))
		check(f.Region == "" || f.Region == RegionBRICS || f.Region == RegionWorld,
			fmt.Sprintf("feed %q: region must be %q, %q or empty", f.Name, RegionBRICS, RegionWorld))
		names[f.Name] = true
		regions[f.Region]++
	}
	check(c.Digest.BRICSShare >= 1 && c.Digest.BRICSShare <= 100, "digest.brics_share must be 1..100")
	check(c.Digest.NearMisses >= 0 && c.Digest.NearMisses <= 10, "digest.near_misses must be 0..10 (0: off)")
	check(c.Digest.AlwaysMinScore >= 0 && c.Digest.AlwaysMinScore <= c.Thresholds.Digest, "digest.always_min_score must be 0..thresholds.digest (0: off)")
	check(c.Digest.NearMisses == 0 || c.Telegram.Feedback, "digest.near_misses needs telegram.feedback")
	// Without BRICS items the quota would hold back every world item.
	check(regions[RegionWorld] == 0 || regions[RegionBRICS] > 0, `feeds: a "world" region needs at least one "brics" feed`)
	if c.X.Enabled {
		check(c.X.MaxPerPoll >= 5 && c.X.MaxPerPoll <= 100, "x.max_posts_per_poll must be 5..100")
		check(c.X.MaxPerDay >= c.X.MaxPerPoll, "x.max_posts_per_day must be >= x.max_posts_per_poll")
		check(c.X.MinInterval > 0, "x.min_interval must be > 0")
		check(c.X.HomeTimeline || c.X.Mentions || len(c.X.Accounts) > 0, "x is enabled but home_timeline, mentions and accounts are all off")
		check(len(c.X.Accounts) <= 100, "x.accounts: at most 100")
		seen := map[string]bool{}
		for _, a := range c.X.Accounts {
			check(xUsername.MatchString(a), fmt.Sprintf("x.accounts: %q is not a valid username (no @)", a))
			check(!seen[strings.ToLower(a)], fmt.Sprintf("x.accounts: %q is listed twice", a))
			seen[strings.ToLower(a)] = true
		}
		s := c.Secrets
		check(s.XConsumerKey != "" && s.XConsumerSecret != "" && s.XAccessToken != "" && s.XAccessSecret != "",
			"x is enabled but X_CONSUMER_KEY, X_CONSUMER_SECRET, X_ACCESS_TOKEN or X_ACCESS_TOKEN_SECRET is missing")
	}
	if c.XSearch.Enabled {
		check(c.Secrets.SocialDataKey != "", "xsearch is enabled but SOCIALDATA_API_KEY is missing")
		check(len(c.XSearch.Accounts) >= 1 && len(c.XSearch.Accounts) <= 100, "xsearch.accounts: 1..100 usernames")
		seen := map[string]bool{}
		for _, a := range c.XSearch.Accounts {
			check(xUsername.MatchString(a), fmt.Sprintf("xsearch.accounts: %q is not a valid username (no @)", a))
			check(!seen[strings.ToLower(a)], fmt.Sprintf("xsearch.accounts: %q is listed twice", a))
			seen[strings.ToLower(a)] = true
		}
		for _, a := range c.XSearch.AlwaysDigest {
			check(seen[strings.ToLower(a)], fmt.Sprintf("xsearch.always_digest: %q is not in xsearch.accounts", a))
		}
		if c.X.Enabled {
			for _, a := range c.X.Accounts {
				// Read through both APIs, it would be billed twice per poll.
				check(!seen[strings.ToLower(a)], fmt.Sprintf("%q is in both x.accounts and xsearch.accounts", a))
			}
		}
		check(c.XSearch.MinInterval > 0, "xsearch.min_interval must be > 0")
		check(c.XSearch.MaxPerDay >= 20, "xsearch.max_posts_per_day must be >= 20")
		check(c.XSearch.MaxArticles >= 0, "xsearch.max_articles_per_day must be >= 0")
	}
	check(c.LLM.Model != "" && c.LLM.ClaudePath != "", "llm.model or llm.claude_path is empty")
	check(strings.HasPrefix(c.LLM.HomeDir, "/"), "llm.home_dir must be an absolute path")
	check(efforts[c.LLM.ScoreEffort] && efforts[c.LLM.DigestEffort], "llm efforts must be low|medium|high|xhigh|max")
	check(strings.TrimSpace(c.LLM.Interests) != "", "llm.interests is empty")
	check(len(c.LLM.Examples) <= llm.MaxExamples, fmt.Sprintf("llm.examples: at most %d", llm.MaxExamples))
	for i, e := range c.LLM.Examples {
		n := utf8.RuneCountInString(e.Title)
		check(strings.TrimSpace(e.Title) != "" && n <= llm.MaxExampleRunes && !strings.ContainsFunc(e.Title, unicode.IsControl),
			fmt.Sprintf("llm.examples[%d]: title must be 1..%d characters, without control characters", i, llm.MaxExampleRunes))
		check(e.Score >= 0 && e.Score <= 10, fmt.Sprintf("llm.examples[%d]: score must be 0..10", i))
	}
	check(c.LLM.ScoreBatch >= 5 && c.LLM.ScoreBatch <= 50, "llm.score_batch must be 5..50")
	check(len(c.Filter.Drop) <= maxDrop, fmt.Sprintf("filter.drop: at most %d entries", maxDrop))
	dropSeen := map[string]bool{}
	for _, p := range c.Filter.Drop {
		n := utf8.RuneCountInString(p)
		check(n >= 2 && n <= 100 && strings.TrimSpace(p) == p && !strings.ContainsFunc(p, unicode.IsControl) &&
			strings.ContainsFunc(p, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }),
			fmt.Sprintf("filter.drop: %q must be 2..100 characters with a letter or digit, no control characters and no leading or trailing space", p))
		k := strings.ToLower(strings.Join(strings.Fields(p), " "))
		check(!dropSeen[k], fmt.Sprintf("filter.drop: %q is listed twice", p))
		dropSeen[k] = true
	}
	check(c.Thresholds.Urgent >= 0 && c.Thresholds.Urgent <= 10 && c.Thresholds.Digest >= 0 && c.Thresholds.Digest <= 10,
		"thresholds must be 0..10")
	check(c.Thresholds.MaxUrgentPoll >= 0, "thresholds.max_urgent_per_poll must be >= 0")
	check(c.Thresholds.MaxPingAge > 0, "thresholds.max_ping_age must be > 0")
	check(c.Thresholds.RescoreHNPoints >= 0 && c.Thresholds.RescoreXLikes >= 0,
		"thresholds.rescore_hn_points and thresholds.rescore_x_likes must be >= 0 (0: off)")
	check(c.Thresholds.QuietHours.valid(), `thresholds.quiet_hours: from and to must be different times like "23:00"`)
	seen := map[string]bool{}
	for _, src := range c.Thresholds.NeverPing {
		check(names[src], fmt.Sprintf("thresholds.never_ping: %q is not hn, x or a feed name", src))
		check(!seen[src], fmt.Sprintf("thresholds.never_ping: %q is listed twice", src))
		seen[src] = true
	}
	for src, b := range c.Thresholds.Bias {
		check(names[src], fmt.Sprintf("thresholds.bias: %q is not hn, x or a feed name", src))
		check(b >= -MaxBias && b <= MaxBias, fmt.Sprintf("thresholds.bias: %q must be -%d..%d", src, MaxBias, MaxBias))
	}
	check(chatID.MatchString(c.Telegram.ChatID), fmt.Sprintf("telegram.chat_id %q must be a number or @channelname", c.Telegram.ChatID))
	if c.Telegram.Feedback {
		_, err := c.FeedbackChatID()
		check(err == nil, "telegram.feedback needs telegram.chat_id to be your private chat with the bot (a positive number)")
	}
	check(c.Alarms.PollAfter >= 0, "alarms.poll_after must be >= 0 (0: off)")
	check(c.Alarms.DigestAfter >= 0, "alarms.digest_after must be >= 0 (0: off)")
	check(c.Alarms.SourceFailures >= 0, "alarms.source_failures must be >= 0 (0: off)")
	check(c.Alarms.QuietAfter == 0 || time.Duration(c.Alarms.QuietAfter) >= 24*time.Hour, "alarms.quiet_after must be at least 24h (0: off)")
	if c.Alarms.HeartbeatURL != "" {
		u, err := url.Parse(c.Alarms.HeartbeatURL)
		check(err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "", "alarms.heartbeat_url must be an http(s) URL")
	}
	check(c.Secrets.ClaudeOAuthToken != "", "CLAUDE_CODE_OAUTH_TOKEN is missing (run: claude setup-token)")
	check(c.Secrets.TelegramToken != "", "TELEGRAM_BOT_TOKEN is missing")
	return errors.Join(errs...)
}
