package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	newssources "github.com/al-maisan/newsagent/internal/sources"
	"github.com/al-maisan/newsagent/internal/store"
)

const day = 24 * time.Hour

func TestQuietLimit(t *testing.T) {
	at := func(days ...float64) (out []time.Time) {
		for _, d := range days {
			out = append(out, now.Add(time.Duration(d*float64(day))))
		}
		return out
	}
	for name, tc := range map[string]struct {
		arrivals []time.Time
		limit    time.Duration
		ok       bool
	}{
		"none":           {nil, 0, false},
		"nine polls":     {at(0, 2, 4, 6, 8, 10, 12, 14, 16), 0, false},
		"a short burst":  {at(0, 0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 3, 4), 0, false},
		"daily":          {at(0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14), 3 * day, true},
		"weekend breaks": {at(0, 1, 2, 5, 6, 7, 8, 9, 12, 13, 14), 9 * day, true},
		"every 3 days":   {at(0, 3, 6, 9, 12, 15, 18, 21, 24, 27), 9 * day, true},
	} {
		if limit, ok := quietLimit(tc.arrivals, 3*day); limit != tc.limit || ok != tc.ok {
			t.Errorf("%s: %v %v, want %v %v", name, limit, ok, tc.limit, tc.ok)
		}
	}
}

func TestCheckQuiet(t *testing.T) {
	ctx := context.Background()
	a, sent := newApp(t, &fakeModel{}, nil)
	clock := now
	a.Now = func() time.Time { return clock }
	a.QuietAfter = 3 * day
	a.Watch = []Watch{
		{Name: "lwn", Items: store.Origin{Source: "lwn"}, Source: "lwn"},
		{Name: "broken", Items: store.Origin{Source: "broken"}, Source: "broken"},
		{Name: "rare", Items: store.Origin{Source: "rare"}, Source: "rare"},
		{Name: "@Bell", Items: store.Origin{Source: "x", Author: "bell"}, Source: "xsearch", Part: "search 1"},
		{Name: "@zoe", Items: store.Origin{Source: "x", Author: "zoe"}, Source: "xsearch", Part: "search 2"},
	}
	n := 0
	add := func(src, author string) {
		t.Helper()
		n++
		it := store.Item{Source: src, ExtID: fmt.Sprint(n), Title: "t", URL: fmt.Sprintf("https://e.com/%d", n), Author: author, Published: clock}
		if _, err := a.Store.Insert(ctx, []store.Item{it}, clock); err != nil {
			t.Fatal(err)
		}
	}
	// step moves on by a day; the sources in down fail.
	step := func(down ...string) {
		clock = clock.Add(day)
		is := func(name string) error {
			for _, d := range down {
				if d == name {
					return errors.New("503")
				}
			}
			return nil
		}
		for _, src := range []string{"lwn", "broken", "rare", "xsearch"} {
			a.noteSource(ctx, src, clock, is(src))
		}
		a.NoteFeeds(ctx, "xsearch", map[string]error{"search 1": is("search 1"), "search 2": is("search 2")})
	}
	check := func(what string, want ...string) {
		t.Helper()
		*sent = nil
		a.checkQuiet(ctx, clock)
		if len(want) == 0 {
			if len(*sent) != 0 {
				t.Fatalf("%s: sent %q", what, *sent)
			}
			return
		}
		if len(*sent) != 1 || strings.Count((*sent)[0], "last new item") != len(want) {
			t.Fatalf("%s: sent %q, want one message with %q", what, *sent, want)
		}
		for _, w := range want {
			if !strings.Contains((*sent)[0], "\n"+w+": last new item") {
				t.Fatalf("%s: %q lacks %q", what, (*sent)[0], w)
			}
		}
	}

	for i := range 15 { // all but rare bring something every day
		step()
		for _, src := range []string{"lwn", "broken"} {
			add(src, "")
		}
		add("x", "Bell")
		add("x", "zoe")
		if i%7 == 0 {
			add("rare", "")
		}
		check("regular")
	}
	// Everything stops; broken and search 2 also fail.
	for range 3 {
		step("broken", "search 2")
		check("three days")
	}
	step("broken", "search 2")
	fail := a.Send
	a.Send = func(context.Context, string) error { return errors.New("down") }
	a.checkQuiet(ctx, clock)
	a.Send = fail
	check("sent again after a failed send", "lwn", "@Bell")
	clock = clock.Add(time.Hour)
	check("same day")
	clock = clock.Add(day) // no poll for more than a day: not reported again after it
	// Those that failed work again: the time they were down does not count.
	for range 4 {
		step()
		check("warned once")
	}
	step()
	check("own silence only", "broken", "@zoe")
	// New items end the episode; a new one is reported again.
	add("lwn", "")
	for range 12 {
		step()
		check("limit is three times the longest gap now")
	}
	a.QuietAfter = 0
	check("off")
}

func TestOKSince(t *testing.T) {
	var st sourceStatus
	for i, tc := range []struct {
		hours int
		err   error
		since int // hours
	}{
		{0, nil, 0}, {1, nil, 0}, {2, errors.New("503"), 0}, {20, nil, 0}, {44, nil, 0}, {45, errors.New("503"), 0}, {69, nil, 69}, {70, nil, 69},
	} {
		st.note(now.Add(time.Duration(tc.hours)*time.Hour), tc.err)
		if want := now.Add(time.Duration(tc.since) * time.Hour).Unix(); st.OKSince != want {
			b, _ := json.Marshal(st)
			t.Fatalf("step %d: %s, want ok_since %d", i, b, want)
		}
	}
}

// quietApp returns an app at a time when each account's last stored item is 10
// days old, after 15 days with one item a day.
func quietApp(t *testing.T, accounts ...string) (*App, *[]string) {
	t.Helper()
	a, sent := newApp(t, &fakeModel{}, nil)
	a.QuietAfter = 3 * day
	for _, acc := range accounts {
		a.Watch = append(a.Watch, Watch{Name: "@" + acc, Items: store.Origin{Source: "x", Author: acc}, Source: "xsearch"})
		for d := 25; d >= 10; d-- {
			at := now.Add(-time.Duration(d) * day)
			it := store.Item{Source: "x", ExtID: fmt.Sprint(acc, d), Title: "t", URL: "https://x.com/" + fmt.Sprint(acc, d), Author: acc, Published: at}
			if _, err := a.Store.Insert(context.Background(), []store.Item{it}, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	return a, sent
}

// A status of an older version has no OKSince: an outage before the update
// must not count as silence if the source is skipped in the first poll.
func TestCheckQuietAfterUpdate(t *testing.T) {
	for _, tc := range []struct {
		okSince time.Time
		seen    string // the record of accounts
		sent    int
	}{
		{time.Time{}, `{"since":1}`, 0},
		{now.Add(-20 * day), `{"since":1}`, 1},
		{now.Add(-20 * day), "", 0}, // starts with this poll
	} {
		a, sent := quietApp(t, "bell")
		st := sourceStatus{LastOK: now.Add(-time.Minute).Unix()}
		if !tc.okSince.IsZero() {
			st.OKSince = tc.okSince.Unix()
		}
		a.saveSourceStatus(context.Background(), "xsearch", st)
		if err := a.Store.Set(context.Background(), kvSeen, tc.seen); err != nil {
			t.Fatal(err)
		}
		a.Sources = []Source{{Name: "xsearch", Fetch: func(context.Context) ([]store.Item, func(context.Context) error, error) {
			return nil, nil, newssources.ErrSkipped
		}}}
		if err := a.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(*sent) != tc.sent {
			t.Errorf("ok since %v, record %q: sent %q, want %d", tc.okSince, tc.seen, *sent, tc.sent)
		}
	}
}

// An account is active when it posts or reposts something that is already
// stored under another account.
func TestCheckQuietSeenAccounts(t *testing.T) {
	ctx := context.Background()
	a, sent := quietApp(t, "bell", "zoe")
	a.saveSourceStatus(ctx, "xsearch", sourceStatus{OKSince: now.Add(-20 * day).Unix(), LastOK: now.Unix()})
	post := func(author string) store.Item {
		return store.Item{Source: "x", ExtID: "bell12", Title: "t", URL: "https://x.com/bell12", Author: author, Published: now.Add(-time.Hour)}
	}
	fetched := []store.Item{post("someone")} // recorded only if watched
	a.Sources = []Source{{Name: "xsearch", Fetch: func(context.Context) ([]store.Item, func(context.Context) error, error) { return fetched, nil, nil }}}
	poll := func() {
		t.Helper()
		*sent = nil
		if err := a.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	if len(*sent) != 0 {
		t.Fatalf("warned before the record of accounts is long enough: %q", *sent)
	}
	clock := now
	a.Now = func() time.Time { return clock }
	var zoe store.Item
	for d := 1; d <= 4; d++ {
		if len(*sent) != 0 {
			t.Fatalf("day %d: sent %q", d-1, *sent)
		}
		clock = now.Add(time.Duration(d) * day)
		zoe = post("Zoe")
		zoe.Published = clock.Add(-time.Hour)
		fetched = []store.Item{zoe}
		poll()
	}
	if len(*sent) != 1 || !strings.Contains((*sent)[0], "@bell: last new item "+now.Add(-10*day).Format("2006-01-02 15:04")+" UTC (14 days ago)") || strings.Contains((*sent)[0], "@zoe") {
		t.Fatalf("sent %q", *sent)
	}
	st, err := a.seen(ctx)
	if err != nil || st.Since != now.Unix() || len(st.Last) != 1 || st.Last["zoe"] != zoe.Published.Unix() {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestFormatAge(t *testing.T) {
	for age, want := range map[time.Duration]string{
		-time.Hour: "0m", 20 * time.Second: "0m", 5 * time.Minute: "5m", 59*time.Minute + 40*time.Second: "1h0m", 3*time.Hour + 5*time.Minute: "3h5m",
		47*time.Hour + 59*time.Minute: "47h59m", 48 * time.Hour: "2 days", 293*time.Hour + 26*time.Minute: "12 days",
	} {
		if got := formatAge(age); got != want {
			t.Errorf("%v: %q, want %q", age, got, want)
		}
	}
}
