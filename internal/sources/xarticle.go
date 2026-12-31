package sources

import (
	"context"
	"encoding/json"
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

const (
	kvXSArticles = "xs_articles:" // + YYYY-MM-DD (UTC)
	// xsArticlesTimeout bounds reading all articles of one Fetch, which starts
	// after the searches; xsArticleTimeout bounds each request.
	xsArticlesTimeout = 30 * time.Second
	xsArticleTimeout  = 10 * time.Second
)

var (
	linkOnly = regexp.MustCompile(`^https?://\S+$`)
	tcoLink  = regexp.MustCompile(`^https://t\.co/[A-Za-z0-9]+$`)
	mdImage  = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
)

// xArticle is an X Article: a long text whose post is only a link to it.
type xArticle struct{ title, text string }

// readArticles puts the title and the start of the text of X Articles into
// the items whose post (posts, by ExtID) is only a link to one. Any other item,
// and an article that can't be read, stays as it is. An article is read once: a
// stored item keeps its text and only gets the new counts. The error, if any,
// is SocialData's 401, 402 or 403, after which no more articles are read.
func (x *XSearch) readArticles(ctx context.Context, kv KV, now time.Time, items []store.Item, posts map[string]xsPost) error {
	if len(posts) == 0 {
		return nil
	}
	left := map[string]xsPost{}
	for id, p := range posts {
		left[id] = p
	}
	if x.StoredText != nil {
		for id := range posts {
			text, ok, err := x.StoredText(ctx, id)
			if err != nil {
				slog.Warn("xsearch: looking up a stored post failed", "id", id, "err", err)
			}
			if ok || err != nil {
				delete(left, id)
			}
			if body, _, found := cutCounts(text); ok && found {
				for i := range items {
					if items[i].ExtID == id {
						_, counts, _ := cutCounts(items[i].Text)
						items[i].Text = body + counts
					}
				}
			}
		}
	}
	if x.MaxArticles <= 0 || len(left) == 0 {
		return nil
	}
	b, err := x.articleBudget(ctx, kv, now)
	if err != nil {
		slog.Warn("xsearch: no articles read", "err", err)
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, xsArticlesTimeout)
	defer cancel()
	read := map[string]*xArticle{}
	var denied error
	full := false
	for i := range items {
		id := items[i].ExtID
		p, ok := left[id]
		if !ok {
			continue
		}
		a, done := read[id]
		if !done && denied == nil && ctx.Err() == nil {
			if b.left() <= 0 {
				if !full {
					slog.Info("xsearch daily article limit reached", "used", b.used, "max", b.max)
				}
				full = true
				continue
			}
			a, err = x.article(ctx, b, p)
			read[id] = a
			if err != nil {
				slog.Warn("xsearch: reading an article failed", "id", id, "err", err)
			}
			var he *HTTPError
			if errors.As(err, &he) && (he.Status == http.StatusPaymentRequired || he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden) {
				denied = err
			}
		}
		if a != nil {
			who, _, _ := strings.Cut(items[i].Title, ": ")
			_, counts, _ := cutCounts(items[i].Text)
			items[i].Title = clip(who+": "+a.title, 300)
			items[i].Text = clip(a.text, maxTextRunes) + counts
		}
	}
	return denied
}

// articleBudget returns what is left of today's article requests.
func (x *XSearch) articleBudget(ctx context.Context, kv KV, now time.Time) (*budget, error) {
	b := &budget{kv: kv, key: kvXSArticles + now.UTC().Format("2006-01-02"), max: x.MaxArticles}
	if err := kv.DeleteBefore(ctx, kvXSArticles, b.key); err != nil {
		slog.Warn("xsearch: dropping old article counters failed", "err", err)
	}
	v, err := kv.Get(ctx, b.key)
	if err != nil {
		return nil, fmt.Errorf("article budget: %w", err)
	}
	if v != "" {
		if b.used, err = strconv.Atoi(v); err != nil || b.used < 0 {
			return nil, fmt.Errorf("article budget: bad value %q in %s", v, b.key)
		}
	}
	return b, nil
}

// article returns the X Article that p links to, or nil if there is none.
func (x *XSearch) article(ctx context.Context, b *budget, p xsPost) (*xArticle, error) {
	ctx, cancel := context.WithTimeout(ctx, xsArticleTimeout)
	defer cancel()
	if ok, err := x.linksToArticle(ctx, p); err != nil || !ok {
		return nil, err
	}
	var r struct {
		Source   string `json:"markdown_source"`
		Markdown string `json:"markdown"`
		Article  *struct {
			Title   string `json:"title"`
			Preview string `json:"preview_text"`
		} `json:"article"`
	}
	err := getJSON(ctx, x.Client, x.BaseURL+"/v2/twitter/article/"+url.PathEscape(p.ID), http.Header{"Authorization": {"Bearer " + x.Key}}, &r)
	// Error answers are not billed; a timeout may be, so it counts.
	if he := (*HTTPError)(nil); !errors.As(err, &he) {
		if serr := b.spend(ctx, 1); serr != nil {
			slog.Warn("xsearch: saving the article counter failed", "err", serr)
		}
	}
	if err != nil {
		return nil, err
	}
	if r.Source != "article" || r.Article == nil {
		return nil, nil
	}
	a := &xArticle{title: plain(r.Article.Title), text: plain(mdImage.ReplaceAllString(r.Markdown, " "))}
	if a.text == "" {
		a.text = plain(r.Article.Preview)
	}
	if a.title == "" {
		a.title = a.text
	}
	if a.title == "" {
		return nil, errors.New("article without title and text")
	}
	return a, nil
}

// linksToArticle reports whether p, a post that is only a link, leads to an X
// Article. If the answer lacks the full address, t.co is asked for it: only
// its Location header is read, the target is never opened.
func (x *XSearch) linksToArticle(ctx context.Context, p xsPost) (bool, error) {
	var e struct {
		URLs []struct {
			Expanded string `json:"expanded_url"`
		} `json:"urls"`
	}
	if json.Unmarshal(p.Entities, &e) == nil && len(e.URLs) > 0 {
		for _, l := range e.URLs {
			if isArticleURL(l.Expanded) {
				return true, nil
			}
		}
		return false, nil
	}
	link := plain(p.Text)
	if !tcoLink.MatchString(link) {
		return isArticleURL(link), nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, link, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", userAgent)
	c := *x.Client // same network checks
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	return resp.StatusCode/100 == 3 && isArticleURL(resp.Header.Get("Location")), nil
}

func isArticleURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	switch strings.TrimPrefix(strings.ToLower(u.Host), "www.") {
	case "x.com", "twitter.com":
		return strings.HasPrefix(u.Path, "/i/article/")
	}
	return false
}

// cutCounts splits an X item's text before its " (likes …)" end.
func cutCounts(text string) (body, counts string, found bool) {
	i := strings.LastIndex(text, " (likes ")
	if i < 0 {
		return text, "", false
	}
	return text[:i], text[i:], true
}
