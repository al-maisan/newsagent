package sources

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/al-maisan/newsagent/internal/store"
)

// XSearchBaseURL is the SocialData API, an unofficial X data service.
const XSearchBaseURL = "https://api.socialdata.tools"

// XSearchTimeout bounds one search: later pages of a search over many
// accounts can take longer than NewClient's 30 seconds.
const XSearchTimeout = time.Minute

// xsFetchTimeout bounds all searches of one Fetch together, so a slow API
// leaves the poll enough time to score the other sources' items.
const xsFetchTimeout = 3 * time.Minute

// XSearch reads chosen X accounts through SocialData's search, billed per
// post returned ($0.20 per 1,000); of the searches that find nothing, 3 per
// hour are free, the others cost $0.0002. One query covers many accounts, and
// since_id limits each poll to posts not seen yet.
type XSearch struct {
	Client         *http.Client
	BaseURL        string
	Key            string // SOCIALDATA_API_KEY
	Accounts       []string
	AlwaysDigest   []string // accounts whose posts always reach the digest
	ExcludeReplies bool
	IncludeReposts bool // plain reposts (native retweets) of the accounts
	MinInterval    time.Duration
	MaxPerDay      int    // safety cap on posts read per UTC day
	MaxArticles    int    // cap on X Articles read per UTC day, $0.002 each (0: none)
	Alarms         Alarms // optional
	Feeds          Feeds  // optional: "search 1", "search 2", …

	// StoredText returns the text of the stored post with this id, if any.
	// Optional; without it, articles of known posts are read again.
	StoredText func(ctx context.Context, id string) (text string, ok bool, err error)

	fetchTimeout time.Duration // 0: xsFetchTimeout
}

// Alarm keys of the SocialData source.
const (
	AlarmXSearchCredits  = "xsearch_credits"
	AlarmXSearchAuth     = "xsearch_auth"
	AlarmXSearchDailyCap = "xsearch_daily_cap"
)

const (
	kvXSLastPoll = "xs_last_poll"
	kvXSReads    = "xs_reads:" // + YYYY-MM-DD (UTC)
	kvXSSince    = "xs_since:" // + hash of the query's accounts
	xsMaxQuery   = 512         // our limit; the API documents none
	xsMaxPages   = 5           // per query and poll (about 20 posts each)
)

// XSearchReadsKey returns the kv key holding the SocialData reads for t's UTC day.
func XSearchReadsKey(t time.Time) string { return kvXSReads + t.UTC().Format("2006-01-02") }

type xsPost struct {
	ID           string `json:"id_str"`
	Text         string `json:"full_text"`
	CreatedAt    string `json:"tweet_created_at"`
	LikeCount    int    `json:"favorite_count"`
	RetweetCount int    `json:"retweet_count"`
	ReplyCount   int    `json:"reply_count"`
	Author       struct {
		UserName string `json:"screen_name"`
	} `json:"user"`
	Quoted *xsPost `json:"quoted_status"` // set for quotes, if available
	// Entities holds the full addresses of the text's short links (see
	// links). Raw: an odd one must not cost the whole answer.
	Entities json.RawMessage `json:"entities"`
}

type xsPage struct {
	Tweets []struct {
		xsPost
		Original *xsPost `json:"retweeted_status"` // set for reposts
	} `json:"tweets"`
	NextCursor string `json:"next_cursor"`
}

// xsQuery is one search over a group of accounts.
type xsQuery struct {
	key      string   // stable id of the account group, for its since_id
	text     string   // "(from:a OR from:b) [-filter:replies]"
	accounts []string // in lower case
}

// Fetch returns new posts of the configured accounts and the read position
// to save once they are stored (see Progress), or ErrSkipped if it is too early
// or today's cap is used up. A failing query is logged and skipped; an error
// is returned only if nothing could be read.
func (x *XSearch) Fetch(ctx context.Context, kv KV, now time.Time) ([]store.Item, Progress, error) {
	last, err := kv.Get(ctx, kvXSLastPoll)
	if err != nil {
		return nil, nil, fmt.Errorf("xsearch last poll: %w", err)
	}
	if ts, err := strconv.ParseInt(last, 10, 64); err == nil && now.Sub(time.Unix(ts, 0)) < x.MinInterval {
		return nil, nil, ErrSkipped
	}
	b := &budget{kv: kv, key: kvXSReads + now.UTC().Format("2006-01-02"), max: x.MaxPerDay}
	if err := kv.DeleteBefore(ctx, kvXSReads, b.key); err != nil {
		slog.Warn("xsearch: dropping old read counters failed", "err", err)
	}
	v, err := kv.Get(ctx, b.key)
	if err != nil {
		return nil, nil, fmt.Errorf("xsearch read budget: %w", err)
	}
	if v != "" {
		if b.used, err = strconv.Atoi(v); err != nil || b.used < 0 {
			return nil, nil, fmt.Errorf("xsearch read budget: bad value %q in %s", v, b.key)
		}
	}
	if b.left() <= 0 {
		slog.Info("xsearch daily cap reached", "used", b.used, "max", x.MaxPerDay)
		x.raiseDailyCap(ctx, b)
		return nil, nil, ErrSkipped
	}
	x.clear(ctx, AlarmXSearchDailyCap)

	var items []store.Item
	var errs []error
	progress := Progress{}
	var credits, ok bool
	var authStatus int
	timeout := x.fetchTimeout
	if timeout == 0 {
		timeout = xsFetchTimeout
	}
	// Only for the HTTP calls: counters and alarms are still saved after it.
	httpCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	outcomes := map[string]error{}
	posts := map[string]xsPost{} // by id: those that are only a link
	for i, q := range x.queries() {
		name := searchName(i)
		if b.left() <= 0 {
			outcomes[name] = ErrSkipped
			continue
		}
		got, newest, err := x.search(ctx, httpCtx, kv, b, q, now, posts)
		outcomes[name] = err
		items = append(items, got...)
		if newest != "" {
			progress[kvXSSince+q.key] = newest
		}
		var he *HTTPError
		switch {
		case err == nil:
			ok = true
		case errors.As(err, &he) && he.Status == http.StatusPaymentRequired:
			credits = true
		case errors.As(err, &he) && (he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden):
			authStatus = he.Status
		}
		if err != nil {
			slog.Warn("xsearch query failed", "query", i, "err", err)
			errs = append(errs, err)
		}
	}
	if b.left() <= 0 { // used up by this poll: alarm now, the next poll may be on the next day
		x.raiseDailyCap(ctx, b)
	}
	if !credits && authStatus == 0 {
		var he *HTTPError
		if err := x.readArticles(ctx, kv, now, items, posts); errors.As(err, &he) {
			if credits = he.Status == http.StatusPaymentRequired; !credits {
				authStatus = he.Status
			}
		}
	}
	// Decided once per poll, so one failing query next to working ones
	// can't raise and clear the same alarm on every poll.
	if credits {
		x.raise(ctx, AlarmXSearchCredits, "SocialData balance used up",
			"SocialData answered 402: no X posts until you top up the balance at socialdata.tools.", alarmRepeat)
	} else if ok {
		x.clear(ctx, AlarmXSearchCredits)
	}
	if authStatus != 0 {
		x.raise(ctx, AlarmXSearchAuth, "SocialData access denied",
			fmt.Sprintf("SocialData answered %d: check SOCIALDATA_API_KEY in /etc/newsagent/secrets.env.", authStatus), alarmRepeat)
	} else if ok {
		x.clear(ctx, AlarmXSearchAuth)
	}
	if err := kv.Set(ctx, kvXSLastPoll, strconv.FormatInt(now.Unix(), 10)); err != nil {
		slog.Warn("xsearch: saving last poll time failed", "err", err)
	}
	if !ok && len(items) == 0 && len(errs) > 0 {
		return nil, nil, errors.Join(errs...)
	}
	x.Feeds.note(ctx, outcomes)
	return items, progress, nil
}

func searchName(i int) string { return fmt.Sprintf("search %d", i+1) }

// Searches returns the search (as told to Feeds) that covers each account
// (in lower case).
func (x *XSearch) Searches() map[string]string {
	out := map[string]string{}
	for i, q := range x.queries() {
		for _, a := range q.accounts {
			out[a] = searchName(i)
		}
	}
	return out
}

// queries packs the accounts into as few searches as fit in
// xsMaxQuery, leaving room for since_id/since_time.
func (x *XSearch) queries() []xsQuery {
	filter := ""
	if x.ExcludeReplies {
		filter = " -filter:replies"
	}
	if x.IncludeReposts {
		filter += " include:nativeretweets"
	}
	room := xsMaxQuery - len(filter) - len(" since_time:") - 20 // longest since suffix
	var out []xsQuery
	var group []string
	flush := func() {
		if len(group) == 0 {
			return
		}
		sorted := append([]string(nil), group...)
		sort.Strings(sorted)
		sum := sha1.Sum([]byte(strings.Join(sorted, ",")))
		out = append(out, xsQuery{key: hex.EncodeToString(sum[:8]), text: "(from:" + strings.Join(group, " OR from:") + ")" + filter, accounts: group})
		group = nil
	}
	for _, a := range x.Accounts {
		a = strings.ToLower(a)
		if len(group) > 0 && len("(from:"+strings.Join(append(group, a), " OR from:")+")") > room {
			flush()
		}
		group = append(group, a)
	}
	flush()
	return out
}

// search runs one query, following pages up to xsMaxPages, and returns the
// posts with the query's new since id ("" if unchanged). The since id moves
// forward only when every page was read; after an error the next poll asks
// again (the store dedupes what was already returned). Posts that are only a
// link are added to posts.
func (x *XSearch) search(ctx, httpCtx context.Context, kv KV, b *budget, q xsQuery, now time.Time, posts map[string]xsPost) ([]store.Item, string, error) {
	since, err := kv.Get(ctx, kvXSSince+q.key)
	if err != nil {
		return nil, "", err
	}
	query := q.text + " since_time:" + strconv.FormatInt(now.Add(-firstLook).Unix(), 10)
	if since != "" {
		query = q.text + " since_id:" + since
	}
	digest := map[string]bool{}
	for _, a := range x.AlwaysDigest {
		digest[strings.ToLower(a)] = true
	}
	newest := since
	var out []store.Item
	cursor, more, pages := "", false, 0
	for ; pages < xsMaxPages && b.left() > 0; pages++ {
		var p xsPage
		vals := url.Values{"query": {query}, "type": {"Latest"}}
		if cursor != "" {
			vals.Set("cursor", cursor)
		}
		u := x.BaseURL + "/twitter/search?" + vals.Encode()
		if err := getJSON(httpCtx, x.Client, u, http.Header{"Authorization": {"Bearer " + x.Key}}, &p); err != nil {
			return out, "", err
		}
		if p.Tweets == nil { // not the same as "nothing new"
			return out, "", errors.New("xsearch: answer without a tweets list")
		}
		if err := b.spend(ctx, len(p.Tweets)); err != nil {
			return out, "", err
		}
		before := len(out)
		for _, t := range p.Tweets {
			if t.ID == "" || t.Author.UserName == "" {
				continue
			}
			if newerID(t.ID, newest) {
				newest = t.ID
			}
			it, post := xsItem(t.xsPost, nil), t.xsPost
			if o := t.Original; o != nil && o.ID != "" && o.Author.UserName != "" {
				it, post = xsItem(t.xsPost, o), *o
			}
			if linkOnly.MatchString(plain(post.Text)) {
				posts[post.ID] = post
			}
			if digest[strings.ToLower(t.Author.UserName)] {
				it.Priority = store.PriorityDigest
			}
			out = append(out, it)
		}
		if len(p.Tweets) > 0 && len(out) == before { // format changed?
			return out, "", errors.New("xsearch: no usable posts in the answer")
		}
		// The last page can carry a cursor too; the page after it is empty.
		more = len(p.Tweets) > 0 && p.NextCursor != ""
		if !more {
			break
		}
		cursor = p.NextCursor
	}
	// since_id moves past what is left; Latest is newest first, so those
	// posts can't be fetched later. Say so.
	if more {
		slog.Warn("xsearch: page or daily cap reached, older new posts skipped", "query", q.key, "pages", pages, "left_today", b.left())
	}
	if newest == since {
		return out, "", nil
	}
	return out, newest, nil
}

// xsItem builds the item for t. For a repost (orig set) the item is the
// original post: its id (so a story reposted by several accounts is stored
// once), link and full text, as "@reposter reposted @author: …". Author and
// date stay the reposter's, so always_digest and max_age apply to the repost;
// the original's date only limits pings.
func xsItem(t xsPost, orig *xsPost) store.Item {
	post, prefix := t, "@"+t.Author.UserName+": "
	var origPub time.Time
	if orig != nil {
		post, prefix = *orig, "@"+t.Author.UserName+" reposted @"+orig.Author.UserName+": "
		if origPub = parseTime(orig.CreatedAt); origPub.IsZero() {
			origPub = snowflakeTime(orig.ID)
		}
	}
	text := plain(post.Text)
	var quoted xsPost
	if post.Quoted != nil {
		quoted = *post.Quoted
	}
	return store.Item{
		Source: "x",
		ExtID:  post.ID,
		Title:  clip(prefix+text, 300),
		URL:    "https://x.com/" + url.PathEscape(post.Author.UserName) + "/status/" + url.PathEscape(post.ID),
		Author: t.Author.UserName,
		Text: fmt.Sprintf("%s (likes %d, reposts %d, replies %d)", clip(text, maxTextRunes)+linkRef("links to", post.links(quoted.ID))+
			withRef("quoting", quoted.Author.UserName, quoted.Text)+linkRef("quoted post links to", quoted.links("")), post.LikeCount, post.RetweetCount, post.ReplyCount),
		Published:         parseTime(t.CreatedAt),
		OriginalPublished: origPub,
		Metrics:           true,
		Points:            post.LikeCount,
		Comments:          post.ReplyCount,
		Reposts:           post.RetweetCount,
	}
}

// maxLinks and maxLinkRunes bound the link addresses added to a post's text.
const (
	maxLinks     = 3
	maxLinkRunes = 200
)

// links returns the full addresses of the web links in the post's text, which
// itself only has t.co ones. A link to the post with id quoted is left out:
// that post is shown anyway. The addresses are only shown to the model, never
// fetched.
func (t xsPost) links(quoted string) []string {
	var e struct {
		URLs []struct {
			Expanded string `json:"expanded_url"`
		} `json:"urls"`
	}
	if len(t.Entities) == 0 || json.Unmarshal(t.Entities, &e) != nil {
		return nil
	}
	var out []string
	for _, l := range e.URLs {
		u, err := url.Parse(l.Expanded)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || quoted != "" && strings.HasSuffix(u.Path, "/status/"+quoted) {
			continue
		}
		u.User = nil
		if out = append(out, clip(u.String(), maxLinkRunes)); len(out) == maxLinks {
			break
		}
	}
	return out
}

// linkRef returns " [<how> address, …]", or "" without links.
func linkRef(how string, links []string) string {
	if len(links) == 0 {
		return ""
	}
	return " [" + how + " " + strings.Join(links, ", ") + "]"
}

// newerID reports whether post id a is newer than b (ids are increasing
// decimal numbers; "" is older than everything).
func newerID(a, b string) bool {
	if len(a) != len(b) {
		return len(a) > len(b)
	}
	return a > b
}

// raiseDailyCap alarms once per UTC day (repeat 0); Fetch clears it once the
// new day's budget is there.
func (x *XSearch) raiseDailyCap(ctx context.Context, b *budget) {
	x.raise(ctx, AlarmXSearchDailyCap, "SocialData daily read cap reached",
		fmt.Sprintf("newsagent has read %d of its %d posts for today (UTC day, xsearch.max_posts_per_day). SocialData reads resume after 00:00 UTC.", b.used, b.max), 0)
}

func (x *XSearch) raise(ctx context.Context, key, title, detail string, repeat time.Duration) {
	if x.Alarms != nil {
		x.Alarms.Raise(ctx, key, title, detail, repeat)
	}
}

func (x *XSearch) clear(ctx context.Context, key string) {
	if x.Alarms != nil {
		x.Alarms.Clear(ctx, key)
	}
}
