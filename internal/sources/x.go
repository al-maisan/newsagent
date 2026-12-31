package sources

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/al-maisan/newsagent/internal/store"
)

// XBaseURL is the X API v2 base URL.
const XBaseURL = "https://api.x.com/2"

// KV is the state the X source keeps between runs.
type KV interface {
	Get(ctx context.Context, key string) (string, error)
	Set(ctx context.Context, key, value string) error
	DeleteBefore(ctx context.Context, prefix, bound string) error
}

// Alarms tells the reader about problems that stop a source. Raise sends an
// alarm once, then again every repeat while the problem lasts (repeat 0:
// once per episode); Clear ends the episode.
type Alarms interface {
	Raise(ctx context.Context, key, title, detail string, repeat time.Duration)
	Clear(ctx context.Context, key string)
}

// Feeds is told how each feed of a source did in a Fetch that read at least
// one of them: nil, its error, or ErrSkipped if it was not tried. A feed that
// keeps failing next to working ones would go unnoticed otherwise.
type Feeds func(ctx context.Context, outcomes map[string]error)

func (f Feeds) note(ctx context.Context, outcomes map[string]error) {
	if f != nil {
		f(ctx, outcomes)
	}
}

// Alarm keys of the X source.
const (
	AlarmXCredits  = "x_credits"
	AlarmXAuth     = "x_auth"
	AlarmXDailyCap = "x_daily_cap"
	alarmRepeat    = 6 * time.Hour
)

// X reads, in this order: new posts of selected accounts, mentions of the
// authenticated user, and the home timeline. X bills per post read, so reads
// are capped per request and per UTC day; the order decides what gets the
// budget first. Only selected accounts are guaranteed to reach the digest.
type X struct {
	Client         *http.Client
	BaseURL        string
	Auth           OAuth1
	MaxPerPoll     int // per request
	MaxPerDay      int
	MinInterval    time.Duration
	ExcludeReplies bool
	Mentions       bool
	Accounts       []string // usernames whose posts always reach the digest
	HomeTimeline   bool
	Alarms         Alarms // optional
	Feeds          Feeds  // optional: "accounts", "mentions", "home"

	seen *xSeen // what the requests of the current Fetch returned
}

// xSeen collects request outcomes during one Fetch. Alarms are decided once
// at its end: one failing endpoint next to working ones must not raise and
// clear the same alarm on every poll.
type xSeen struct {
	ok         bool // some request succeeded
	credits    bool // some request got 402
	authStatus int  // last auth failure (401, or 403 on own endpoints)
	authBody   string
}

const (
	kvXUserID   = "x_user_id"
	kvXSinceID  = "x_since_id" // home timeline
	kvXLastPoll = "x_last_poll"
	kvXReads    = "x_reads:"          // + YYYY-MM-DD (UTC)
	kvXSince    = "x_since:"          // + "mentions" or user id
	kvXUID      = "x_uid:"            // + lower-case username
	kvXName     = "x_name:"           // + user id -> "username unix-time-of-lookup"
	nameMaxAge  = 30 * 24 * time.Hour // usernames are looked up again after this
	firstLook   = 24 * time.Hour      // how far back the first read of a feed goes
	notFound    = "-"                 // cached id of a username X does not know
	// xBilled is how many posts X may bill per post read: the post and,
	// through expansions=referenced_tweets.id, the post it quotes and the
	// one it replies to (or the one it reposts).
	xBilled = 3
)

// xPost is a post X returned through an expansion.
type xPost struct {
	ID       string `json:"id"`
	Text     string `json:"text"`
	AuthorID string `json:"author_id"`
}

type xTimeline struct {
	Data []struct {
		ID        string `json:"id"`
		Text      string `json:"text"`
		AuthorID  string `json:"author_id"`
		CreatedAt string `json:"created_at"`
		// ReferencedTweets marks reposts ({"type":"retweeted","id":original})
		// and quotes ({"type":"quoted","id":quoted post}).
		ReferencedTweets []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"referenced_tweets"`
		PublicMetrics struct {
			Likes   int `json:"like_count"`
			Reposts int `json:"retweet_count"`
			Replies int `json:"reply_count"`
		} `json:"public_metrics"`
	} `json:"data"`
	Includes struct {
		Tweets []xPost `json:"tweets"` // referenced posts, billed like the rest
	} `json:"includes"`
	Meta struct {
		NewestID string `json:"newest_id"`
	} `json:"meta"`
}

// XReadsKey returns the kv key holding the X reads for t's UTC day.
func XReadsKey(t time.Time) string { return kvXReads + t.UTC().Format("2006-01-02") }

// budget tracks the posts read today; it is saved after every request.
type budget struct {
	kv        KV
	key       string
	used, max int
}

func (b *budget) left() int { return b.max - b.used }

func (b *budget) spend(ctx context.Context, n int) error {
	b.used += n
	return b.kv.Set(ctx, b.key, strconv.Itoa(b.used))
}

// ErrSkipped is returned by a Fetch that read nothing on purpose (too early, or
// the daily cap is used up). It is neither a success nor a failure.
var ErrSkipped = errors.New("fetch skipped")

// Progress is the read position (since ids, by KV key) a Fetch reached. The
// caller saves it only after storing the items: saved before, a failed store
// would skip posts that were billed already. Not saved, the next poll reads
// them again (billed again; the store ignores duplicates).
type Progress map[string]string

// Save stores the read position.
func (p Progress) Save(ctx context.Context, kv KV) error {
	for k, v := range p {
		if err := kv.Set(ctx, k, v); err != nil {
			return fmt.Errorf("save %s: %w", k, err)
		}
	}
	return nil
}

// Fetch returns new posts and the read position to save once they are stored,
// or ErrSkipped if it is too early or the daily budget is used up. Failing feeds
// are logged and skipped; an error is returned only if no feed could be read.
func (x *X) Fetch(ctx context.Context, kv KV, now time.Time) ([]store.Item, Progress, error) {
	x.seen = &xSeen{}
	defer x.settleAlarms(ctx)
	last, err := kv.Get(ctx, kvXLastPoll)
	if err != nil {
		return nil, nil, fmt.Errorf("x last poll: %w", err)
	}
	if last != "" {
		// A bad value only costs one early read; the daily budget still holds.
		if ts, err := strconv.ParseInt(last, 10, 64); err != nil {
			slog.Warn("x last poll unreadable, ignoring it", "value", last)
		} else if now.Sub(time.Unix(ts, 0)) < x.MinInterval {
			return nil, nil, ErrSkipped
		}
	}
	// The read counter guards paid reads: if it can't be read, read nothing.
	b := &budget{kv: kv, key: kvXReads + now.UTC().Format("2006-01-02"), max: x.MaxPerDay}
	if err := kv.DeleteBefore(ctx, kvXReads, b.key); err != nil {
		slog.Warn("x: dropping old read counters failed", "err", err)
	}
	v, err := kv.Get(ctx, b.key)
	if err != nil {
		return nil, nil, fmt.Errorf("x read budget: %w", err)
	}
	if v != "" {
		if b.used, err = strconv.Atoi(v); err != nil || b.used < 0 {
			return nil, nil, fmt.Errorf("x read budget: bad value %q in %s", v, b.key)
		}
	}
	if b.left() < 5*xBilled { // the API's minimum max_results is 5
		slog.Info("x daily read budget used up", "used", b.used, "max", x.MaxPerDay)
		x.raiseDailyCap(ctx, b)
		return nil, nil, ErrSkipped
	}
	x.clear(ctx, AlarmXDailyCap)
	uid, err := x.userID(ctx, kv)
	if err != nil {
		return nil, nil, err
	}

	var items []store.Item
	var errs []error
	progress := Progress{}
	ok := false // some feed was read
	// read returns ErrSkipped if the daily budget is used up.
	// author: the feed's only author if known (x.accounts), else "".
	read := func(name, path, sinceKey string, mention bool, priority, author string, excludeReplies bool) error {
		if b.left() < 5*xBilled {
			return ErrSkipped
		}
		got, newest, err := x.read(ctx, kv, b, now, path, sinceKey, mention, priority, author, excludeReplies)
		if err != nil {
			slog.Warn("x read failed", "feed", name, "err", err)
			err = fmt.Errorf("x %s: %w", name, err)
			errs = append(errs, err)
			return err
		}
		ok = true
		items = append(items, got...)
		if newest != "" {
			progress[sinceKey] = newest
		}
		return nil
	}
	outcomes := map[string]error{}
	if len(x.Accounts) > 0 {
		ids, err := x.accountIDs(ctx, kv)
		if err != nil {
			errs = append(errs, err)
		}
		// One outcome for all accounts, so many failing at once are one alarm.
		// A protected account (403) fails for good and says nothing about the
		// others.
		tried, failed := false, []error{err}
		for _, a := range x.Accounts {
			if id := ids[strings.ToLower(a)]; id != "" {
				err := read("@"+a, "/users/"+id+"/tweets", kvXSince+id, false, store.PriorityDigest, a, x.ExcludeReplies)
				var he *HTTPError
				if errors.Is(err, ErrSkipped) || errors.As(err, &he) && he.Status == http.StatusForbidden {
					continue
				}
				tried = true
				failed = append(failed, err)
			}
		}
		if outcomes["accounts"] = errors.Join(failed...); outcomes["accounts"] == nil && !tried {
			outcomes["accounts"] = ErrSkipped
		}
	}
	if x.Mentions {
		outcomes["mentions"] = read("mentions", "/users/"+uid+"/mentions", kvXSince+"mentions", true, "", "", false)
	}
	if x.HomeTimeline {
		outcomes["home"] = read("home", "/users/"+uid+"/timelines/reverse_chronological", kvXSinceID, false, "", "", x.ExcludeReplies)
	}
	if b.left() < 5*xBilled { // used up by this poll: alarm now, the next poll may be on the next day
		x.raiseDailyCap(ctx, b)
	}
	// The spend is saved already. Returning the items despite a failed save
	// here costs at most an early next poll.
	if err := kv.Set(ctx, kvXLastPoll, strconv.FormatInt(now.Unix(), 10)); err != nil {
		slog.Warn("x: saving last poll time failed", "err", err)
	}
	if !ok && len(errs) > 0 {
		return nil, nil, errors.Join(errs...)
	}
	x.Feeds.note(ctx, outcomes)
	return items, progress, nil
}

// read fetches one feed's posts newer than the stored since id and returns
// them with the feed's newest id ("" if none). The spend is saved at once,
// the since id is left to the caller (see Progress). Referenced posts are
// expanded so a quote ("Yup.") comes with the post it quotes; they are
// billed and counted, so max_results leaves room for them in the budget.
// Authors come from the username cache, not from expansions=author_id: X
// bills every expanded user ($0.010 per author per UTC day), while a cached
// name costs one lookup per author every nameMaxAge.
func (x *X) read(ctx context.Context, kv KV, b *budget, now time.Time, path, sinceKey string, mention bool, priority, author string, excludeReplies bool) ([]store.Item, string, error) {
	n := min(x.MaxPerPoll, b.left()/xBilled, 100)
	if n < 5 {
		return nil, "", nil
	}
	q := url.Values{
		"max_results": {strconv.Itoa(n)},
		"post.fields": {"created_at,author_id,public_metrics,referenced_tweets"},
		"expansions":  {"referenced_tweets.id"},
	}
	if excludeReplies {
		q.Set("exclude", "replies")
	}
	since, err := kv.Get(ctx, sinceKey)
	if err != nil {
		return nil, "", err
	}
	if since != "" {
		q.Set("since_id", since)
	} else {
		q.Set("start_time", now.Add(-firstLook).UTC().Format(time.RFC3339))
	}
	var tl xTimeline
	if err := x.get(ctx, path, q, &tl); err != nil {
		return nil, "", err
	}
	if err := b.spend(ctx, len(tl.Data)+len(tl.Includes.Tweets)); err != nil {
		return nil, "", err
	}

	refs := make(map[string]xPost, len(tl.Includes.Tweets))
	for _, t := range tl.Includes.Tweets {
		refs[t.ID] = t
	}
	// Quoted and replied-to posts are context for the model; their authors'
	// names are looked up like the posts' own.
	var ids []string
	for _, p := range tl.Data {
		if author == "" {
			ids = append(ids, p.AuthorID)
		}
		for _, r := range p.ReferencedTweets {
			if c, ok := refs[r.ID]; ok && (r.Type == "quoted" || r.Type == "replied_to") {
				ids = append(ids, c.AuthorID)
			}
		}
	}
	names := x.usernames(ctx, kv, ids, now)
	var out []store.Item
	for _, p := range tl.Data {
		if p.ID == "" {
			continue
		}
		name := author
		if name == "" {
			name = names[p.AuthorID]
		}
		// Billed already: keep the post even if its author's name is unknown.
		id, text := p.ID, plain(p.Text)
		title, link := text, "https://x.com/i/web/status/"+url.PathEscape(id)
		if name != "" {
			title = "@" + name + ": " + text
			link = "https://x.com/" + url.PathEscape(name) + "/status/" + url.PathEscape(id)
		}
		// A repost is stored as its original, like xsearch does, so the same
		// post reposted by several accounts or read by both sources is one
		// item. Its author comes from "RT @author: …" (a lookup would be
		// billed), its text from the expanded original (the RT text is cut).
		var orig time.Time
		var refText []string // what the post quotes or replies to
		for _, r := range p.ReferencedTweets {
			c, ok := refs[r.ID]
			switch {
			case r.Type == "quoted" && ok:
				refText = append(refText, withRef("quoting", names[c.AuthorID], c.Text))
			case r.Type == "replied_to" && ok:
				refText = append(refText, withRef("replying to", names[c.AuthorID], c.Text))
			case r.Type == "retweeted" && r.ID != "" && id == p.ID:
				id, link, orig = r.ID, "https://x.com/i/web/status/"+url.PathEscape(r.ID), snowflakeTime(r.ID)
				if m := rtPrefix.FindStringSubmatch(text); m != nil {
					if text = m[2]; ok && plain(c.Text) != "" {
						text = plain(c.Text)
					}
					link = "https://x.com/" + url.PathEscape(m[1]) + "/status/" + url.PathEscape(r.ID)
					if name != "" {
						title = "@" + name + " reposted @" + m[1] + ": " + text
					}
				}
			}
		}
		out = append(out, store.Item{
			Source:    "x",
			ExtID:     id,
			Title:     clip(title, 300),
			URL:       link,
			Author:    name,
			Text:      fmt.Sprintf("%s (likes %d, reposts %d, replies %d)", clip(text, maxTextRunes)+strings.Join(refText, ""), p.PublicMetrics.Likes, p.PublicMetrics.Reposts, p.PublicMetrics.Replies),
			Published: parseTime(p.CreatedAt),
			// The original's date comes from its id: an expansion would be billed.
			OriginalPublished: orig,
			Priority:          priority,
			Mention:           mention,
			Metrics:           true,
			Points:            p.PublicMetrics.Likes,
			Comments:          p.PublicMetrics.Replies,
			Reposts:           p.PublicMetrics.Reposts,
		})
	}
	return out, tl.Meta.NewestID, nil
}

// accountIDs maps lower-case usernames to user ids. Ids are cached; new
// usernames are looked up in one batched request. Usernames X does not know
// are cached as notFound, so they cost one lookup only.
func (x *X) accountIDs(ctx context.Context, kv KV) (map[string]string, error) {
	ids := map[string]string{}
	var missing []string
	for _, a := range x.Accounts {
		key := strings.ToLower(a)
		id, err := kv.Get(ctx, kvXUID+key)
		if err != nil {
			return ids, err
		}
		if id == notFound {
			continue
		}
		if id != "" {
			ids[key] = id
		} else {
			missing = append(missing, a)
		}
	}
	if len(missing) == 0 {
		return ids, nil
	}
	var res struct {
		Data []struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		} `json:"data"`
	}
	if err := x.get(ctx, "/users/by", url.Values{"usernames": {strings.Join(missing, ",")}}, &res); err != nil {
		return ids, fmt.Errorf("x users/by: %w", err)
	}
	for _, u := range res.Data {
		key := strings.ToLower(u.Username)
		if u.ID == "" {
			continue
		}
		if err := kv.Set(ctx, kvXUID+key, u.ID); err != nil {
			return ids, err
		}
		ids[key] = u.ID
	}
	for _, a := range missing {
		if key := strings.ToLower(a); ids[key] == "" {
			slog.Warn("x account not found, skipping it", "username", a)
			if err := kv.Set(ctx, kvXUID+key, notFound); err != nil {
				return ids, err
			}
		}
	}
	return ids, nil
}

// usernames maps author ids to usernames. Cached names younger than
// nameMaxAge are used as they are; the rest are looked up in one request
// (X bills $0.010 per user returned). Lookup problems are only logged: a
// stale or missing name must never cost a billed post.
func (x *X) usernames(ctx context.Context, kv KV, ids []string, now time.Time) map[string]string {
	names := map[string]string{}
	var missing []string
	for _, id := range ids {
		if _, done := names[id]; done || id == "" {
			continue
		}
		v, err := kv.Get(ctx, kvXName+id)
		if err != nil {
			slog.Warn("x: reading username cache failed", "err", err)
		}
		name, ts, _ := strings.Cut(v, " ")
		names[id] = name
		if t, err := strconv.ParseInt(ts, 10, 64); name == "" || err != nil || now.Sub(time.Unix(t, 0)) > nameMaxAge {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return names
	}
	var res struct {
		Data []struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		} `json:"data"`
	}
	if err := x.get(ctx, "/users", url.Values{"ids": {strings.Join(missing, ",")}, "user.fields": {"username"}}, &res); err != nil {
		slog.Warn("x: username lookup failed, using cached names", "authors", len(missing), "err", err)
		return names
	}
	for _, u := range res.Data {
		if u.ID == "" || u.Username == "" {
			continue
		}
		names[u.ID] = u.Username
		if err := kv.Set(ctx, kvXName+u.ID, u.Username+" "+strconv.FormatInt(now.Unix(), 10)); err != nil {
			slog.Warn("x: saving username failed", "err", err)
		}
	}
	return names
}

// snowflakeTime returns when the X post with this id was created, or zero:
// post ids are snowflakes holding milliseconds since the X epoch
// (https://docs.x.com/fundamentals/x-ids).
func snowflakeTime(id string) time.Time {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(int64(n>>22) + 1288834974657).UTC()
}

// withRef returns " [<how> @author: text]" for a post that a post quotes or
// replies to, so the model sees what "Yup." answers; "" if text is empty.
func withRef(how, author, text string) string {
	if text = plain(text); text == "" {
		return ""
	}
	who := "a post"
	if author != "" {
		who = "@" + author
	}
	return " [" + how + " " + who + ": " + clip(text, maxTextRunes) + "]"
}

// rtPrefix splits a repost's text "RT @author: text".
var rtPrefix = regexp.MustCompile(`(?s)^RT @(\w{1,15}): ?(.*)$`)

// userID returns the authenticated user's id, looked up once and cached.
func (x *X) userID(ctx context.Context, kv KV) (string, error) {
	if id, err := kv.Get(ctx, kvXUserID); err != nil || id != "" {
		return id, err
	}
	var me struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := x.get(ctx, "/users/me", nil, &me); err != nil {
		return "", fmt.Errorf("x users/me: %w", err)
	}
	if me.Data.ID == "" {
		return "", errors.New("x users/me: empty id")
	}
	return me.Data.ID, kv.Set(ctx, kvXUserID, me.Data.ID)
}

func (x *X) get(ctx context.Context, path string, q url.Values, v any) error {
	base := x.BaseURL + path
	u := base
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	hdr := http.Header{"Authorization": {x.Auth.header(http.MethodGet, base, q)}}
	err := getJSON(ctx, x.Client, u, hdr, v)
	if s := x.seen; s != nil {
		var he *HTTPError
		switch {
		case err == nil:
			s.ok = true
		case !errors.As(err, &he):
		case he.Status == http.StatusPaymentRequired:
			s.credits = true
		// 403 on another account's posts (e.g. a protected account) is not
		// an auth problem; on the user's own endpoints it is.
		case he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden && !strings.HasSuffix(path, "/tweets"):
			s.authStatus, s.authBody = he.Status, he.Body
		}
	}
	return err
}

// settleAlarms raises or clears the X alarms from what this Fetch saw. A
// Fetch without requests (too early, budget used up) changes nothing.
func (x *X) settleAlarms(ctx context.Context) {
	s := x.seen
	x.seen = nil
	if s.credits {
		x.raise(ctx, AlarmXCredits, "X API credits used up",
			"X answered 402 Payment Required: no X reads until you buy credits or raise the spend cap (console.x.com → Billing → Credits).", alarmRepeat)
	} else if s.ok {
		x.clear(ctx, AlarmXCredits)
	}
	if s.authStatus != 0 {
		x.raise(ctx, AlarmXAuth, "X API access denied",
			fmt.Sprintf("X answered %d: check the X keys in /etc/newsagent/secrets.env and the app's permissions on console.x.com. Details: %s", s.authStatus, s.authBody), alarmRepeat)
	} else if s.ok {
		x.clear(ctx, AlarmXAuth)
	}
}

// raiseDailyCap alarms once per UTC day (repeat 0); Fetch clears it once the
// new day's budget is there.
func (x *X) raiseDailyCap(ctx context.Context, b *budget) {
	x.raise(ctx, AlarmXDailyCap, "X daily read cap reached",
		fmt.Sprintf("newsagent has read %d of its %d posts for today (UTC day). X reads resume after 00:00 UTC.", b.used, b.max), 0)
}

func (x *X) raise(ctx context.Context, key, title, detail string, repeat time.Duration) {
	if x.Alarms != nil {
		x.Alarms.Raise(ctx, key, title, detail, repeat)
	}
}

func (x *X) clear(ctx context.Context, key string) {
	if x.Alarms != nil {
		x.Alarms.Clear(ctx, key)
	}
}
