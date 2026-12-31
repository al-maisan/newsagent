package store

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStore(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	items := []Item{{Source: "a", ExtID: "1", Title: "one", URL: "https://e/1"}, {Source: "a", ExtID: "2", Title: "two", URL: "https://e/2"}}
	if n, err := s.Insert(ctx, items, now); err != nil || n != 2 {
		t.Fatalf("insert: n=%d err=%v", n, err)
	}
	if n, err := s.Insert(ctx, items, now); err != nil || n != 0 {
		t.Fatalf("re-insert must be ignored: n=%d err=%v", n, err)
	}
	un, err := s.Unscored(ctx, now.Add(-time.Hour), 10)
	if err != nil || len(un) != 2 {
		t.Fatalf("unscored: %v %v", un, err)
	}
	// Only item 1 gets a score; item 2 counts one failed attempt.
	if err := s.SaveScores(ctx, []int64{un[0].ID, un[1].ID}, []Score{{ID: un[0].ID, Score: 9, Summary: "s"}}); err != nil {
		t.Fatal(err)
	}
	if un, _ = s.Unscored(ctx, now.Add(-time.Hour), 10); len(un) != 1 || un[0].ExtID != "2" {
		t.Fatalf("want item 2 unscored, got %v", un)
	}
	for range MaxScoreAttempts {
		s.SaveScores(ctx, []int64{un[0].ID}, nil)
	}
	if un, _ = s.Unscored(ctx, now.Add(-time.Hour), 10); len(un) != 0 {
		t.Fatalf("item 2 should be given up, got %v", un)
	}

	// Scored 9 but not sent yet: already counts as reported.
	if titles, _ := s.UrgentTitles(ctx, PingRules{MinScore: 9}, now.Add(-time.Hour), now.Add(-time.Hour)); len(titles) != 1 || titles[0] != "one" {
		t.Fatalf("pending titles %v", titles)
	}
	urg, err := s.PendingUrgent(ctx, PingRules{MinScore: 9}, now.Add(-time.Hour), 5)
	if err != nil || len(urg) != 1 || urg[0].Summary != "s" {
		t.Fatalf("urgent: %v %v", urg, err)
	}
	if err := s.MarkUrgentSent(ctx, urg[0].ID, now); err != nil {
		t.Fatal(err)
	}
	if urg, _ = s.PendingUrgent(ctx, PingRules{MinScore: 9}, now.Add(-time.Hour), 5); len(urg) != 0 {
		t.Fatalf("urgent not marked")
	}
	if titles, _ := s.UrgentTitles(ctx, PingRules{MinScore: 9}, now.Add(-time.Hour), now.Add(-time.Hour)); len(titles) != 1 || titles[0] != "one" {
		t.Fatalf("titles %v", titles)
	}

	if err := s.Set(ctx, "k", "v1"); err != nil {
		t.Fatal(err)
	}
	s.Set(ctx, "k", "v2")
	if v, _ := s.Get(ctx, "k"); v != "v2" {
		t.Fatalf("kv got %q", v)
	}
	if v, err := s.Get(ctx, "missing"); v != "" || err != nil {
		t.Fatalf("missing key: %q %v", v, err)
	}

	if n, err := s.Prune(ctx, now.Add(UndatedRetention+time.Second)); err != nil || n != 2 {
		t.Fatalf("prune: %d %v", n, err)
	}
}

func TestCounts(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	if _, err := s.Insert(ctx, []Item{{Source: "a", ExtID: "1", Title: "one", URL: "https://e/1"}}, now); err != nil {
		t.Fatal(err)
	}
	c, err := s.Counts(ctx, PingRules{MinScore: 9}, 6, 0, now)
	if err != nil || c.Items != 1 || c.Unscored != 1 || c.PendingPings != 0 || c.PendingDigests != 0 {
		t.Fatalf("unscored counts: %+v %v", c, err)
	}
	un, _ := s.Unscored(ctx, now.Add(-time.Hour), 10)
	if err := s.SaveScores(ctx, []int64{un[0].ID}, []Score{{ID: un[0].ID, Score: 10}}); err != nil {
		t.Fatal(err)
	}
	c, err = s.Counts(ctx, PingRules{MinScore: 9}, 6, 0, now)
	if err != nil || c.Unscored != 0 || c.PendingPings != 1 || c.PendingDigests != 1 {
		t.Fatalf("scored counts: %+v %v", c, err)
	}
	if err := s.MarkUrgentSent(ctx, un[0].ID, now); err != nil {
		t.Fatal(err)
	}
	if c, _ = s.Counts(ctx, PingRules{MinScore: 9}, 6, 0, now); c.PendingPings != 0 {
		t.Fatalf("ping not cleared: %+v", c)
	}
	// Steering and duplicate flags do not hide items from the digest backlog,
	// matching PendingDigest (steering items can still reach the digest).
	if _, err := s.Insert(ctx, []Item{{Source: "a", ExtID: "2", Title: "two", URL: "https://e/2"}}, now); err != nil {
		t.Fatal(err)
	}
	un, _ = s.Unscored(ctx, now.Add(-time.Hour), 10)
	if err := s.SaveScores(ctx, []int64{un[0].ID}, []Score{{ID: un[0].ID, Score: 8, Steering: true, Duplicate: true}}); err != nil {
		t.Fatal(err)
	}
	if c, _ = s.Counts(ctx, PingRules{MinScore: 9}, 6, 0, now); c.PendingPings != 0 || c.PendingDigests != 2 {
		t.Fatalf("digest backlog with steering item: %+v", c)
	}
}

func TestEvalItems(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	if _, err := s.Insert(ctx, []Item{
		{Source: "a", ExtID: "1", Title: "one", URL: "https://e/1", Published: now.Add(-time.Hour)},
		{Source: "a", ExtID: "2", Title: "two", URL: "https://e/2"},
		{Source: "a", ExtID: "3", Title: "filtered", URL: "https://e/3"},
	}, now); err != nil {
		t.Fatal(err)
	}
	un, _ := s.Unscored(ctx, now.Add(-time.Hour), 10)
	if err := s.SaveScores(ctx, []int64{un[0].ID, un[1].ID}, []Score{
		{ID: un[0].ID, Score: 9, Summary: "good"},
		{ID: un[1].ID, Score: 7, Duplicate: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUrgentSent(ctx, un[0].ID, now); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkDigest(ctx, Daily, []int64{un[1].ID}, nil, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordMessage(ctx, Sent{MessageID: 5, Items: []int64{un[0].ID}}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ApplyVotes(ctx, []Vote{{MessageID: 5, Value: 1, At: now}}, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE items SET score = -1 WHERE ext_id = '3'`); err != nil {
		t.Fatal(err)
	}
	items, err := s.EvalItems(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].ID != un[0].ID || items[1].ID != un[1].ID {
		t.Fatalf("eval items: %+v", items)
	}
	if items[0].Score != 9 || !items[0].UrgentSent || items[0].DigestSent || items[0].Vote != 1 || items[0].Summary != "good" {
		t.Fatalf("first eval item: %+v", items[0])
	}
	if items[1].Score != 7 || !items[1].Duplicate || items[1].UrgentSent || !items[1].DigestSent || items[1].Vote != 0 {
		t.Fatalf("second eval item: %+v", items[1])
	}
}

func TestUrgentTitlesWindows(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	items := []Item{
		{Source: "a", ExtID: "pending", Title: "old pending", URL: "https://e/pending"},
		{Source: "a", ExtID: "pinged", Title: "old pinged", URL: "https://e/pinged"},
	}
	if _, err := s.Insert(ctx, items, now); err != nil {
		t.Fatal(err)
	}
	un, err := s.Unscored(ctx, now.Add(-time.Hour), 10)
	if err != nil || len(un) != 2 {
		t.Fatalf("unscored: %v %v", un, err)
	}
	if err := s.SaveScores(ctx, []int64{un[0].ID, un[1].ID}, []Score{
		{ID: un[0].ID, Score: 10}, {ID: un[1].ID, Score: 10},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUrgentSent(ctx, un[1].ID, now.Add(-3*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE items SET fetched_at = ? WHERE id IN (?, ?)`, now.Add(-3*24*time.Hour).Unix(), un[0].ID, un[1].ID); err != nil {
		t.Fatal(err)
	}
	r := PingRules{MinScore: 9}
	// The old pending item can't ping anymore (fetched 3 days ago), so the
	// model must not be told about it; the pinged item still is.
	if urg, _ := s.PendingUrgent(ctx, r, now.Add(-24*time.Hour), 10); len(urg) != 0 {
		t.Fatalf("old pending item pings: %+v", urg)
	}
	titles, err := s.UrgentTitles(ctx, r, now.Add(-7*24*time.Hour), now.Add(-24*time.Hour))
	if err != nil || strings.Join(titles, " ") != "old pinged" {
		t.Fatalf("urgent titles: got %q (%v)", titles, err)
	}
}

func TestPriority(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	since := now.Add(-time.Hour)
	ins := func(prio string, mention bool) {
		if _, err := s.Insert(ctx, []Item{{Source: "x", ExtID: "1", Title: "p", URL: "https://x/1", Priority: prio, Mention: mention}}, now); err != nil {
			t.Fatal(err)
		}
	}
	ins("", false)
	ins(PriorityDigest, false) // account post
	ins("", true)              // same post as a mention; digest must survive
	un, err := s.Unscored(ctx, since, 5)
	if err != nil || len(un) != 1 || un[0].Priority != PriorityDigest || !un[0].Mention {
		t.Fatalf("want digest item with mention flag, got %+v (%v)", un, err)
	}
	if urg, _ := s.PendingUrgent(ctx, PingRules{MinScore: 9}, since, 5); len(urg) != 0 {
		t.Fatalf("unscored mention must not be pending: %+v", urg)
	}
	if dig, _ := s.PendingDigest(ctx, false, 6, 0, since, 5, 5); len(dig) != 1 || dig[0].ExtID != "1" {
		t.Fatalf("digest item must stay in the digest: %+v", dig)
	}
	if err := s.SaveScores(ctx, []int64{un[0].ID}, []Score{{ID: un[0].ID, Score: 9}}); err != nil {
		t.Fatal(err)
	}
	urg, _ := s.PendingUrgent(ctx, PingRules{MinScore: 9}, since, 5)
	if len(urg) != 1 || !urg[0].Mention {
		t.Fatalf("high-scoring mention must be pending: %+v", urg)
	}
}

func TestPendingUrgentNeedsScore(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	items := []Item{
		{Source: "x", ExtID: "low", Title: "low", URL: "https://x/low", Author: "friend", Mention: true},
		{Source: "x", ExtID: "dup", Title: "dup", URL: "https://x/dup", Author: "friend", Mention: true},
		{Source: "x", ExtID: "ok", Title: "ok", URL: "https://x/ok", Author: "friend", Mention: true},
		{Source: "x", ExtID: "steer", Title: "steer", URL: "https://x/steer", Author: "friend", Mention: true},
	}
	if _, err := s.Insert(ctx, items, now); err != nil {
		t.Fatal(err)
	}
	un, _ := s.Unscored(ctx, now.Add(-time.Hour), 10)
	if len(un) != 4 {
		t.Fatalf("want 4 unscored items, got %+v", un)
	}
	byExt := make(map[string]int64)
	for _, it := range un {
		byExt[it.ExtID] = it.ID
	}
	if err := s.SaveScores(ctx, []int64{byExt["low"], byExt["dup"], byExt["ok"], byExt["steer"]}, []Score{
		{ID: byExt["low"], Score: 8},
		{ID: byExt["dup"], Score: 10, Duplicate: true},
		{ID: byExt["ok"], Score: 9},
		{ID: byExt["steer"], Score: 10, Steering: true},
	}); err != nil {
		t.Fatal(err)
	}
	urg, err := s.PendingUrgent(ctx, PingRules{MinScore: 9, Follows: []string{"friend"}}, now.Add(-time.Hour), 10)
	if err != nil || len(urg) != 1 || urg[0].ExtID != "ok" {
		t.Fatalf("want only the high-scoring non-duplicate, non-steering mention, got %+v (%v)", urg, err)
	}
	titles, err := s.UrgentTitles(ctx, PingRules{MinScore: 9, Follows: []string{"friend"}}, now.Add(-time.Hour), now.Add(-time.Hour))
	if err != nil || len(titles) != 1 || titles[0] != "ok" {
		t.Fatalf("want only the high-scoring non-duplicate, non-steering title, got %q (%v)", titles, err)
	}
}

func TestPingRulesMentions(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	since := now.Add(-time.Hour)
	mention := func(id, author string) Item {
		return Item{Source: "x", ExtID: id, Title: id, URL: "https://x/" + id, Author: author, Mention: true}
	}
	items := []Item{
		mention("stranger", "stranger"),
		mention("anon", ""),
		mention("listed", "Listed"),
		mention("home", "homie"),
		{Source: "x", ExtID: "homepost", Title: "homepost", URL: "https://x/homepost", Author: "HOMIE"},
		{Source: "x", ExtID: "acct", Title: "acct", URL: "https://x/acct", Priority: PriorityDigest, Mention: true},
		{Source: "feed", ExtID: "news", Title: "news", URL: "https://e/news"},
		// Not from X: the same author name must not count as followed.
		{Source: "feed", ExtID: "feedpost", Title: "feedpost", URL: "https://e/feedpost", Author: "stranger"},
		// Empty authors must not match each other.
		{Source: "x", ExtID: "noname", Title: "noname", URL: "https://x/noname"},
	}
	if _, err := s.Insert(ctx, items, now); err != nil {
		t.Fatal(err)
	}
	un, _ := s.Unscored(ctx, since, 20)
	var ids []int64
	var scores []Score
	for _, it := range un {
		ids = append(ids, it.ID)
		if it.ExtID != "homepost" && it.ExtID != "feedpost" && it.ExtID != "noname" {
			scores = append(scores, Score{ID: it.ID, Score: 10})
		}
	}
	if err := s.SaveScores(ctx, ids, scores); err != nil {
		t.Fatal(err)
	}
	r := PingRules{MinScore: 9, Follows: []string{"LISTED"}}
	urg, err := s.PendingUrgent(ctx, r, since, 20)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range urg {
		got = append(got, it.ExtID)
	}
	if want := "listed home acct news"; strings.Join(got, " ") != want {
		t.Fatalf("pending urgent: got %q, want %q", got, want)
	}
	titles, err := s.UrgentTitles(ctx, r, since, since)
	if err != nil || strings.Join(titles, " ") != "listed home acct news" {
		t.Fatalf("urgent titles: got %q (%v)", titles, err)
	}
	// Without the follows list only the listed mention drops out.
	if urg, _ = s.PendingUrgent(ctx, PingRules{MinScore: 9}, since, 20); len(urg) != 3 {
		t.Fatalf("want 3 pending without follows, got %+v", urg)
	}
	// Mentions from strangers still reach the digest.
	dig, _ := s.PendingDigest(ctx, false, 6, 0, since, 20, 20)
	found := false
	for _, it := range dig {
		found = found || it.ExtID == "stranger"
	}
	if !found {
		t.Fatalf("stranger's mention missing from the digest: %+v", dig)
	}
}

func TestPingRulesNeverPingAndChecks(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	since := now.Add(-time.Hour)
	items := []Item{
		{Source: "hn", ExtID: "1", Title: "hn", URL: "https://e/1"},
		{Source: "lwn", ExtID: "2", Title: "lwn", URL: "https://e/2"},
		{Source: "ars", ExtID: "3", Title: "ars", URL: "https://e/3"},
	}
	if _, err := s.Insert(ctx, items, now); err != nil {
		t.Fatal(err)
	}
	un, _ := s.Unscored(ctx, since, 10)
	var ids []int64
	var scores []Score
	for _, it := range un {
		ids = append(ids, it.ID)
		scores = append(scores, Score{ID: it.ID, Score: 10})
	}
	if err := s.SaveScores(ctx, ids, scores); err != nil {
		t.Fatal(err)
	}
	r := PingRules{MinScore: 9, NeverPing: []string{"hn", "lwn"}}
	if urg, err := s.PendingUrgent(ctx, r, since, 10); err != nil || len(urg) != 1 || urg[0].Source != "ars" {
		t.Fatalf("never_ping sources pending: %+v (%v)", urg, err)
	}
	if titles, _ := s.UrgentTitles(ctx, r, since, since); strings.Join(titles, " ") != "ars" {
		t.Fatalf("never_ping sources in urgent titles: %q", titles)
	}
	// A check that keeps failing leaves the item to the digest.
	for i := 1; i <= MaxPingChecks; i++ {
		if n, err := s.CountPingCheck(ctx, ids[2]); err != nil || n != i {
			t.Fatalf("count ping check: %d %v", n, err)
		}
	}
	if urg, _ := s.PendingUrgent(ctx, r, since, 10); len(urg) != 0 {
		t.Fatalf("item pending after %d failed checks: %+v", MaxPingChecks, urg)
	}
	if titles, _ := s.UrgentTitles(ctx, r, since, since); len(titles) != 0 {
		t.Fatalf("given-up item in urgent titles: %q", titles)
	}
	if dig, _ := s.PendingDigest(ctx, false, 6, 0, since, 10, 10); len(dig) != 3 {
		t.Fatalf("items that may not ping must reach the digest: %+v", dig)
	}
}

func TestPingRulesNotBefore(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)
	items := []Item{
		{Source: "a", ExtID: "1", Title: "old", URL: "https://e/1", Published: now.Add(-13 * time.Hour)},
		{Source: "a", ExtID: "2", Title: "fresh", URL: "https://e/2", Published: now.Add(-11 * time.Hour)},
		{Source: "a", ExtID: "3", Title: "undated-new", URL: "https://e/3"},
		{Source: "a", ExtID: "5", Title: "old-reposted", URL: "https://e/5", Published: now.Add(-time.Hour), OriginalPublished: now.Add(-13 * time.Hour)},
	}
	if _, err := s.Insert(ctx, items, now); err != nil {
		t.Fatal(err)
	}
	undatedOld := Item{Source: "a", ExtID: "4", Title: "undated-old", URL: "https://e/4"}
	if _, err := s.Insert(ctx, []Item{undatedOld}, now.Add(-13*time.Hour)); err != nil {
		t.Fatal(err)
	}
	un, _ := s.Unscored(ctx, since, 10)
	var ids []int64
	var scores []Score
	for _, it := range un {
		ids = append(ids, it.ID)
		scores = append(scores, Score{ID: it.ID, Score: 10})
	}
	if err := s.SaveScores(ctx, ids, scores); err != nil {
		t.Fatal(err)
	}
	r := PingRules{MinScore: 9, NotBefore: now.Add(-12 * time.Hour)}
	var got []string
	urg, err := s.PendingUrgent(ctx, r, since, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range urg {
		got = append(got, it.Title)
	}
	if strings.Join(got, " ") != "fresh undated-new" {
		t.Fatalf("pending: %q", got)
	}
	if titles, _ := s.UrgentTitles(ctx, r, since, since); strings.Join(titles, " ") != "fresh undated-new" {
		t.Fatalf("old news in urgent titles: %q", titles)
	}
	if urg, _ := s.PendingUrgent(ctx, PingRules{MinScore: 9}, since, 10); len(urg) != 5 {
		t.Fatalf("zero NotBefore must not limit: %+v", urg)
	}
}

func TestBackup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "newsagent.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	if _, err := s.Insert(ctx, []Item{{Source: "a", ExtID: "1", Title: "keep me", URL: "https://e/1"}}, now); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "backup.db")
	if err := s.Backup(ctx, dst); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode: %v %v", fi, err)
	}
	if err := s.Backup(ctx, dst); err == nil {
		t.Fatal("backup over an existing file must fail")
	}
	b, err := Open(dst)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer b.Close()
	un, err := b.Unscored(ctx, now.Add(-time.Hour), 10)
	if err != nil || len(un) != 1 || un[0].Title != "keep me" {
		t.Fatalf("backup contents: %v %+v", err, un)
	}
}

func TestIntegrityCheckRefusesCorruptDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.db")
	if err := os.WriteFile(path, []byte("this is not a sqlite database, just garbage bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("corrupt db opened")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := OpenContext(ctx, filepath.Join(t.TempDir(), "new.db")); err == nil {
		t.Fatal("canceled context opened a database")
	}
}

func TestQuickCheckFindsDamage(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var items []Item
	for i := range 200 {
		items = append(items, Item{Source: "a", ExtID: strconv.Itoa(i), Title: strings.Repeat("t", 200), URL: "https://e.com/" + strconv.Itoa(i)})
	}
	if _, err := s.Insert(ctx, items, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.QuickCheck(ctx); err != nil {
		t.Fatal(err)
	}
	var page, size int64 // an index page: opening the database doesn't read it
	if err := s.db.QueryRow(`SELECT rootpage, (SELECT page_size FROM pragma_page_size) FROM sqlite_master WHERE name = 'items_canon'`).Scan(&page, &size); err != nil {
		t.Fatal(err)
	}
	s.Close()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{0xff}, int(size)), (page-1)*size); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.QuickCheck(ctx); err == nil {
		t.Fatal("damaged database passed the check")
	}
}

func TestNewDatabaseTakesNoSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if snaps, _ := filepath.Glob(path + ".pre-migrate-*"); len(snaps) != 0 {
		t.Fatalf("snapshot of an empty database: %v", snaps)
	}
}

func TestMigrateSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(schema, "mention        INTEGER NOT NULL DEFAULT 0,\n", "", 1)
	if _, err := db.Exec(old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO items (source, ext_id, title, url, fetched_at) VALUES ('a', '1', 'old row', 'https://e', 1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	snaps, err := filepath.Glob(path + ".pre-migrate-*")
	if err != nil || len(snaps) != 1 {
		t.Fatalf("pre-migration snapshots: %v %v", snaps, err)
	}
	if fi, err := os.Stat(snaps[0]); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot mode: %v %v", fi, err)
	}
	bdb, err := sql.Open("sqlite", snaps[0])
	if err != nil {
		t.Fatal(err)
	}
	defer bdb.Close()
	var n int
	if err := bdb.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('items') WHERE name = 'mention'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("snapshot was taken after migration: n=%d err=%v", n, err)
	}
	if err := bdb.QueryRow(`SELECT COUNT(*) FROM items WHERE title = 'old row'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("snapshot lost data: n=%d err=%v", n, err)
	}
	bdb.Close()
	// Reopening a migrated database must not make another snapshot.
	s.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s2.Close()
	if snaps, _ := filepath.Glob(path + ".pre-migrate-*"); len(snaps) != 1 {
		t.Fatalf("unexpected snapshot on second open: %v", snaps)
	}
}

// oldFeedback returns the schema from before votes kept their item.
func oldFeedback(t *testing.T) string {
	t.Helper()
	old, _, ok := strings.Cut(schema, ",\n	source       TEXT,\n	url          TEXT")
	if !ok {
		t.Fatal("test setup: feedback's item columns not found in schema")
	}
	return old + "\n);"
}

func TestMigrateAddsPriority(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(oldFeedback(t), "priority       TEXT    NOT NULL DEFAULT '',\n", "", 1)
	old = strings.Replace(old, "mention        INTEGER NOT NULL DEFAULT 0,\n", "", 1)
	old = strings.Replace(old, "hourly_sent_at INTEGER,\n", "", 1)
	old = strings.Replace(old, "score_retries  INTEGER NOT NULL DEFAULT 0,\n", "", 1)
	old = strings.Replace(old, "urgent_rejected INTEGER NOT NULL DEFAULT 0,\n", "", 1)
	old = strings.Replace(old, "ping_checks    INTEGER NOT NULL DEFAULT 0,\n", "", 1)
	for _, c := range []string{"points         INTEGER,\n", "comments       INTEGER,\n", "reposts        INTEGER,\n", "scored_points  INTEGER,\n", "rescored       INTEGER NOT NULL DEFAULT 0,\n"} {
		old = strings.Replace(old, c, "", 1)
	}
	old = strings.Replace(old, "canon_url      TEXT    NOT NULL DEFAULT '',\n", "", 1)
	old = strings.Replace(old, "dup_of         INTEGER,\n", "", 1)
	old = strings.Replace(old, "score_reason   TEXT    NOT NULL DEFAULT '',\n", "", 1)
	old = strings.Replace(old, "digest_repeat  INTEGER NOT NULL DEFAULT 0,\n", "", 1)
	old = strings.Replace(old, "hourly_repeat  INTEGER NOT NULL DEFAULT 0,\n", "", 1)
	if strings.Contains(old, "priority ") || strings.Contains(old, "mention ") || strings.Contains(old, "hourly_sent_at") || strings.Contains(old, "score_retries") || strings.Contains(old, "urgent_rejected") || strings.Contains(old, "ping_checks") ||
		strings.Contains(old, "points") || strings.Contains(old, "comments") || strings.Contains(old, "reposts") || strings.Contains(old, "scored_points") || strings.Contains(old, "rescored") || strings.Contains(old, "canon_url") || strings.Contains(old, "dup_of") ||
		strings.Contains(old, "_repeat") || strings.Contains(old, "score_reason") {
		t.Fatal("test setup: a migrated column was not found in schema")
	}
	if _, err := db.Exec(old); err != nil {
		t.Fatal(err)
	}
	db.Exec(`INSERT INTO items (source, ext_id, title, url, fetched_at) VALUES ('a', '1', 't', 'https://e', 1), ('a', '2', 't2', 'https://e/two', ?)`, time.Now().Unix())
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Insert(context.Background(), []Item{{Source: "a", ExtID: "1", Title: "t", URL: "https://e", Priority: PriorityDigest, Mention: true}}, time.Now()); err != nil {
		t.Fatalf("insert after migration: %v", err)
	}
	if err := s.MarkDigestSent(context.Background(), Hourly, []int64{1}, time.Now()); err != nil {
		t.Fatalf("hourly column after migration: %v", err)
	}
	if _, err := s.DigestSources(context.Background(), false, time.Unix(0, 0)); err != nil {
		t.Fatalf("repeat columns after migration: %v", err)
	}
	if err := s.SaveScores(context.Background(), nil, []Score{{ID: 99, Reason: "r"}}); err != nil {
		t.Fatalf("score_reason column after migration: %v", err)
	}
	un, err := s.Unscored(context.Background(), time.Unix(0, 0), 1)
	if err != nil || len(un) != 1 || !un[0].Mention || un[0].Priority != PriorityDigest {
		t.Fatalf("mention/priority columns after migration: %v %+v", err, un)
	}
	if _, err := s.UrgentTitles(context.Background(), PingRules{MinScore: 9}, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
		t.Fatalf("urgent_rejected/ping_checks/rescored columns after migration: %v", err)
	}
	// The old row has no numbers; a later fetch fills them in.
	if un[0].Metrics {
		t.Fatalf("old row must have no engagement numbers: %+v", un[0])
	}
	if _, err := s.Insert(context.Background(), []Item{{Source: "a", ExtID: "1", Title: "t", URL: "https://e", Text: "5 points", Metrics: true, Points: 5}}, time.Now()); err != nil {
		t.Fatalf("refresh after migration: %v", err)
	}
	if un, err = s.Unscored(context.Background(), time.Unix(0, 0), 10); err != nil || !un[0].Metrics || un[0].Points != 5 {
		t.Fatalf("engagement columns after migration: %v %+v", err, un)
	}
	if _, err := s.RescoreRising(context.Background(), Rising{MinScore: 6, HNPoints: 1}, time.Unix(0, 0)); err != nil {
		t.Fatalf("rescore after migration: %v", err)
	}
	var canon string
	if err := s.db.QueryRow(`SELECT canon_url FROM items WHERE id = 2`).Scan(&canon); err != nil || canon != "e/two" {
		t.Fatalf("canon_url not backfilled: %q %v", canon, err)
	}
	// A new item with the same link from another source is linked to it.
	if _, err := s.Insert(context.Background(), []Item{{Source: "b", ExtID: "1", Title: "t", URL: "https://www.e/two/"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if dupOf(t, s, "b", "1") != 2 {
		t.Fatal("new item not linked to the migrated one")
	}
}

func TestMigratePingToMention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(schema, "mention        INTEGER NOT NULL DEFAULT 0,\n", "", 1)
	if _, err := db.Exec(old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO items (source, ext_id, title, url, fetched_at, priority) VALUES ('x', '1', 't', 'https://e', 1, 'ping')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	un, err := s.Unscored(context.Background(), time.Unix(0, 0), 10)
	if err != nil || len(un) != 1 || !un[0].Mention || un[0].Priority != "" {
		t.Fatalf("old ping row not migrated: %v %+v", err, un)
	}
}

func TestDigestKinds(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	since := now.Add(-time.Hour)
	s.Insert(ctx, []Item{{Source: "a", ExtID: "1", Title: "t", URL: "https://e/1"}}, now)
	un, _ := s.Unscored(ctx, since, 5)
	s.SaveScores(ctx, []int64{un[0].ID}, []Score{{ID: un[0].ID, Score: 8}})
	id := []int64{un[0].ID}

	if err := s.MarkDigestSent(ctx, Hourly, id, now); err != nil {
		t.Fatal(err)
	}
	if h, _ := s.PendingDigest(ctx, false, 6, 0, since, 5, 5); len(h) != 0 {
		t.Fatal("hourly must skip items already sent hourly")
	}
	if d, _ := s.PendingDigest(ctx, false, 6, 0, since, 5, 5); len(d) != 0 {
		t.Fatal("daily must skip items an hourly update already showed")
	}
}

func TestMigrateConcurrent(t *testing.T) {
	for round := range 30 {
		path := filepath.Join(t.TempDir(), "old.db")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		old := strings.Replace(schema, "priority       TEXT    NOT NULL DEFAULT '',\n", "", 1)
		old = strings.Replace(old, "hourly_sent_at INTEGER,\n", "", 1)
		old = strings.Replace(old, "score_retries  INTEGER NOT NULL DEFAULT 0,\n", "", 1)
		old = strings.Replace(old, "urgent_rejected INTEGER NOT NULL DEFAULT 0,\n", "", 1)
		// Like a real database: newsagent always ran it in WAL mode.
		if _, err := db.Exec(`PRAGMA journal_mode=WAL;` + old); err != nil {
			t.Fatal(err)
		}
		db.Close()
		errs := make(chan error, 8)
		for range 8 {
			go func() {
				s, err := Open(path)
				if err == nil {
					s.Close()
				}
				errs <- err
			}()
		}
		for range 8 {
			if err := <-errs; err != nil {
				t.Fatalf("round %d: concurrent open: %v", round, err)
			}
		}
		if snaps, _ := filepath.Glob(path + ".pre-migrate-*"); len(snaps) != 1 {
			t.Fatalf("round %d: concurrent opens took %d snapshots: %v", round, len(snaps), snaps)
		}
	}
}

func TestOpenConcurrentFresh(t *testing.T) {
	for round := range 30 {
		path := filepath.Join(t.TempDir(), "new.db")
		errs := make(chan error, 8)
		for range 8 {
			go func() {
				s, err := Open(path)
				if err == nil {
					s.Close()
				}
				errs <- err
			}()
		}
		for range 8 {
			if err := <-errs; err != nil {
				t.Fatalf("round %d: concurrent open: %v", round, err)
			}
		}
	}
}

func TestScoreRetriesGiveUp(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	s.Insert(ctx, []Item{{Source: "a", ExtID: "1", Title: "t", URL: "https://e"}}, now)
	un, _ := s.Unscored(ctx, now.Add(-time.Hour), 10)
	for range MaxScoreRetries - 1 {
		if err := s.CountScoreRetry(ctx, []int64{un[0].ID}); err != nil {
			t.Fatal(err)
		}
	}
	if un, _ = s.Unscored(ctx, now.Add(-time.Hour), 10); len(un) != 1 {
		t.Fatal("given up too early")
	}
	s.CountScoreRetry(ctx, []int64{un[0].ID})
	if un, _ = s.Unscored(ctx, now.Add(-time.Hour), 10); len(un) != 0 {
		t.Fatalf("not given up after %d retries", MaxScoreRetries)
	}
}

func TestPruneKeepsUndatedLonger(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	items := []Item{
		{Source: "f", ExtID: "dated", Title: "d", URL: "https://e/1", Published: now.Add(-time.Hour)},
		{Source: "f", ExtID: "undated", Title: "u", URL: "https://e/2"},
	}
	s.Insert(ctx, items, now)
	if n, err := s.Prune(ctx, now.Add(Retention+time.Hour)); err != nil || n != 1 {
		t.Fatalf("want only the dated item pruned: %d %v", n, err)
	}
	// The undated item is still known, so it is not new again.
	if n, _ := s.Insert(ctx, items[1:], now.Add(Retention+time.Hour)); n != 0 {
		t.Fatal("undated item re-inserted after 30 days")
	}
	if n, err := s.Prune(ctx, now.Add(UndatedRetention+time.Hour)); err != nil || n != 1 {
		t.Fatalf("want the undated item pruned after a year: %d %v", n, err)
	}
}

func TestDeleteBefore(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, k := range []string{"x_reads:2026-11-22", "x_reads:2026-11-23", "x_reads:2026-11-24", "x_reads", "x_since_id", "a"} {
		s.Set(ctx, k, "1")
	}
	if err := s.DeleteBefore(ctx, "x_reads:", "x_reads:2026-11-24"); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"x_reads:2026-11-22": "", "x_reads:2026-11-23": "", "x_reads:2026-11-24": "1", "x_reads": "1", "x_since_id": "1", "a": "1"} {
		if v, _ := s.Get(ctx, k); v != want {
			t.Errorf("%s = %q, want %q", k, v, want)
		}
	}
	if err := s.DeleteBefore(ctx, "x_reads:", "zzz"); err == nil {
		t.Error("bound without prefix: want error")
	}
}

func TestRejectedPingNotReported(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	s.Insert(ctx, []Item{{Source: "a", ExtID: "1", Title: "sent", URL: "https://e/1"}, {Source: "a", ExtID: "2", Title: "rejected", URL: "https://e/2"}}, now)
	un, _ := s.Unscored(ctx, now.Add(-time.Hour), 10)
	s.SaveScores(ctx, []int64{un[0].ID, un[1].ID}, []Score{{ID: un[0].ID, Score: 9}, {ID: un[1].ID, Score: 9}})
	s.MarkUrgentSent(ctx, un[0].ID, now)
	if err := s.MarkUrgentRejected(ctx, un[1].ID, now); err != nil {
		t.Fatal(err)
	}
	if titles, _ := s.UrgentTitles(ctx, PingRules{MinScore: 9}, now.Add(-time.Hour), now.Add(-time.Hour)); len(titles) != 1 || titles[0] != "sent" {
		t.Fatalf("rejected ping must not count as reported: %v", titles)
	}
	if urg, _ := s.PendingUrgent(ctx, PingRules{MinScore: 9}, now.Add(-time.Hour), 5); len(urg) != 0 {
		t.Fatalf("rejected ping must not be sent again: %+v", urg)
	}
}

func TestPendingDigestCapsDigestItems(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	var items []Item
	for i := range 6 {
		items = append(items, Item{Source: "x", ExtID: fmt.Sprint("d", i), Title: "d", URL: "https://x/d", Priority: PriorityDigest})
	}
	for i := range 3 {
		items = append(items, Item{Source: "hn", ExtID: fmt.Sprint("n", i), Title: "n", URL: "https://n"})
	}
	s.Insert(ctx, items, now)
	un, _ := s.Unscored(ctx, now.Add(-time.Hour), 20)
	var ids []int64
	var scores []Score
	for _, it := range un {
		ids = append(ids, it.ID)
		scores = append(scores, Score{ID: it.ID, Score: 7})
	}
	s.SaveScores(ctx, ids, scores)
	since := now.Add(-time.Hour)

	got, err := s.PendingDigest(ctx, false, 6, 0, since, 5, 2)
	if err != nil {
		t.Fatal(err)
	}
	var digest, news int
	for _, it := range got {
		if it.Priority == PriorityDigest {
			digest++
		} else {
			news++
		}
	}
	if len(got) != 5 || digest != 2 || news != 3 {
		t.Fatalf("want 2 digest + 3 news items, got %d + %d", digest, news)
	}
	// Unused digest slots go to news; news never exceeds the total limit.
	if got, _ := s.PendingDigest(ctx, false, 6, 0, since, 4, 10); len(got) != 4 {
		t.Fatalf("total limit: got %d", len(got))
	}
}

func TestRecentDigestTitles(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 24, 15, 0, 0, 0, time.UTC)
	s.Insert(ctx, []Item{
		{Source: "a", ExtID: "1", Title: "daily", URL: "https://e/1"},
		{Source: "a", ExtID: "2", Title: "hourly", URL: "https://e/2"},
		{Source: "a", ExtID: "3", Title: "old", URL: "https://e/3"},
		{Source: "a", ExtID: "4", Title: "pending", URL: "https://e/4"},
	}, now)
	un, _ := s.Unscored(ctx, now.Add(-time.Hour), 10)
	s.MarkDigestSent(ctx, Daily, []int64{un[0].ID}, now)
	s.MarkDigestSent(ctx, Hourly, []int64{un[1].ID}, now.Add(time.Hour))
	s.MarkDigestSent(ctx, Daily, []int64{un[2].ID}, now.Add(-48*time.Hour))
	since := now.Add(-24 * time.Hour)
	if got, _ := s.RecentDigestTitles(ctx, false, since, 10); len(got) != 2 || got[0] != "hourly" || got[1] != "daily" {
		t.Fatalf("got %q (newest first, both kinds, not older than since)", got)
	}
	if got, _ := s.RecentDigestTitles(ctx, false, since, 1); len(got) != 1 {
		t.Fatalf("limit: %q", got)
	}
}

func TestDailyRecapMode(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	since := now.Add(-time.Hour)
	s.Insert(ctx, []Item{{Source: "a", ExtID: "h", Title: "hourly", URL: "https://e/h"}, {Source: "a", ExtID: "d", Title: "daily", URL: "https://e/d"}}, now)
	un, _ := s.Unscored(ctx, since, 5)
	s.SaveScores(ctx, []int64{un[0].ID, un[1].ID}, []Score{{ID: un[0].ID, Score: 8}, {ID: un[1].ID, Score: 8}})
	s.MarkDigestSent(ctx, Hourly, []int64{un[0].ID}, now)
	s.MarkDigestSent(ctx, Daily, []int64{un[1].ID}, now)
	// Recap: the hourly-sent item comes back for the daily; the daily-sent one doesn't.
	if d, _ := s.PendingDigest(ctx, true, 6, 0, since, 5, 5); len(d) != 1 || d[0].Title != "hourly" {
		t.Fatalf("recap pending: %+v", d)
	}
	if d, _ := s.PendingDigest(ctx, false, 6, 0, since, 5, 5); len(d) != 0 {
		t.Fatalf("each-item-once pending: %+v", d)
	}
	// Recap compares only with earlier dailies.
	if got, _ := s.RecentDigestTitles(ctx, true, now.Add(-24*time.Hour), 10); len(got) != 1 || got[0] != "daily" {
		t.Fatalf("recap titles: %q", got)
	}
}

func TestKeepAccountsInDigest(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	if _, err := s.Insert(ctx, []Item{
		{Source: "x", ExtID: "1", Title: "a", URL: "https://x/1", Author: "ESR", Mention: true},
		{Source: "x", ExtID: "2", Title: "b", URL: "https://x/2", Author: "fan", Mention: true},
		{Source: "x", ExtID: "3", Title: "c", URL: "https://x/3", Author: "esr"},
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.KeepAccountsInDigest(ctx, []string{"Esr"}); err != nil {
		t.Fatal(err)
	}
	if err := s.KeepAccountsInDigest(ctx, nil); err != nil {
		t.Fatal(err)
	}
	un, _ := s.Unscored(ctx, now.Add(-time.Hour), 5)
	got := map[string]string{}
	for _, it := range un {
		got[it.ExtID] = it.Priority
	}
	if got["1"] != PriorityDigest || got["2"] != "" || got["3"] != "" {
		t.Fatalf("only the followed account's mention gets digest priority: %v", got)
	}
}

func TestScoreBatchGroupsXApart(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	since := now.Add(-time.Hour)
	var items []Item
	for i, src := range []string{"hn", "x", "lwn", "x", "hn"} {
		items = append(items, Item{Source: src, ExtID: fmt.Sprint(i), Title: fmt.Sprint(i), URL: "https://e/" + fmt.Sprint(i)})
	}
	s.Insert(ctx, items, now)
	var got []string
	for {
		b, err := s.ScoreBatch(ctx, since, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) == 0 {
			break
		}
		var ids []int64
		var scores []Score
		titles := ""
		for _, it := range b {
			ids = append(ids, it.ID)
			scores = append(scores, Score{ID: it.ID})
			titles += it.Title
		}
		s.SaveScores(ctx, ids, scores)
		got = append(got, titles)
	}
	// Oldest first; each batch is X posts only or other sources only.
	if want := []string{"02", "13", "4"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("batches %q, want %q", got, want)
	}
}

func TestFilteredScoreResetOnUpgrade(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	since := now.Add(-time.Hour)
	post := func(id string) Item { return Item{Source: "x", ExtID: id, Title: id, URL: "https://x/" + id} }
	s.Insert(ctx, []Item{post("m"), post("d"), post("keep")}, now)
	un, _ := s.Unscored(ctx, since, 10)
	var ids []int64
	var scores []Score
	for _, it := range un {
		ids = append(ids, it.ID)
		scores = append(scores, Score{ID: it.ID, Score: ScoreFiltered})
	}
	s.SaveScores(ctx, ids, scores)
	if got, _ := s.PendingDigest(ctx, false, 0, 0, since, 10, 10); len(got) != 0 {
		t.Fatalf("filtered items must not reach the digest: %+v", got)
	}
	if got, _ := s.PendingUrgent(ctx, PingRules{MinScore: 0}, since, 10); len(got) != 0 {
		t.Fatalf("filtered items must not ping: %+v", got)
	}
	// Seen again as a mention or an always-digest post: scored after all.
	m, d := post("m"), post("d")
	m.Mention, d.Priority = true, PriorityDigest
	s.Insert(ctx, []Item{m, d, post("keep")}, now)
	un, _ = s.Unscored(ctx, since, 10)
	if len(un) != 2 || un[0].ExtID != "m" || un[1].ExtID != "d" {
		t.Fatalf("want m and d unscored again, got %+v", un)
	}
}

func TestInsertRefreshesEngagement(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	t0 := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	hn := Item{Source: "hn", ExtID: "1", Title: "story", URL: "https://e/1", Text: "10 points, 0 comments", Metrics: true, Points: 10}
	feed := Item{Source: "f", ExtID: "1", Title: "post", URL: "https://e/2", Text: "first"}
	if n, err := s.Insert(ctx, []Item{hn, feed}, t0); err != nil || n != 2 {
		t.Fatalf("insert: %d %v", n, err)
	}
	hn.Text, hn.Points, hn.Comments, hn.Reposts = "250 points, 80 comments", 250, 80, -1
	feed.Text = "changed"
	if n, err := s.Insert(ctx, []Item{hn, feed}, t0.Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("re-insert: %d %v", n, err)
	}
	// fetched_at stays the first fetch: the item is still found after t0.
	un, err := s.Unscored(ctx, t0.Add(-time.Minute), 10)
	if err != nil || len(un) != 2 {
		t.Fatalf("unscored: %v %+v", err, un)
	}
	if h := un[0]; !h.Metrics || h.Points != 250 || h.Comments != 80 || h.Reposts != 0 || h.Text != "250 points, 80 comments" {
		t.Fatalf("hn not refreshed: %+v", h)
	}
	// Items without numbers keep their first text.
	if f := un[1]; f.Metrics || f.Text != "first" {
		t.Fatalf("feed item changed: %+v", f)
	}
	// Numbers never go down (an X repost shows lower numbers); Text changes
	// only when none fell and some rose.
	steps := []struct {
		text                     string
		points, comments, repost int
		wantText                 string
		wantP, wantC             int
	}{
		{"0 points, 0 comments", 0, 0, 0, "250 points, 80 comments", 250, 80},
		{"300 points, 10 comments", 300, 10, 0, "250 points, 80 comments", 300, 80},
		{"300 points, 80 comments", 300, 80, 0, "250 points, 80 comments", 300, 80},
		{"310 points, 90 comments", 310, 90, 0, "310 points, 90 comments", 310, 90},
	}
	for i, st := range steps {
		hn.Text, hn.Points, hn.Comments, hn.Reposts = st.text, st.points, st.comments, st.repost
		if _, err := s.Insert(ctx, []Item{hn}, t0.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		un, _ = s.Unscored(ctx, t0.Add(-time.Minute), 1)
		if h := un[0]; h.Text != st.wantText || h.Points != st.wantP || h.Comments != st.wantC {
			t.Fatalf("step %d: %+v", i, h)
		}
	}
}

func TestRescoreRising(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	t0 := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	mk := func(src, id string, points int) Item {
		return Item{Source: src, ExtID: id, Title: id, URL: "https://e/" + id, Metrics: true, Points: points}
	}
	digest := mk("hn", "digest", 10)
	digest.Priority = PriorityDigest
	// "high" had its points already when it was scored low: not re-scored.
	first := []Item{mk("hn", "rising", 10), mk("hn", "flat", 10), mk("hn", "good", 10), mk("hn", "sent", 10), digest,
		mk("hn", "high", 500), mk("x", "x1", 10), {Source: "f", ExtID: "f1", Title: "f1", URL: "https://e/f1"}}
	if _, err := s.Insert(ctx, first, t0); err != nil {
		t.Fatal(err)
	}
	// Filtered out without a model call (score -1): never re-scored.
	if _, err := s.Insert(ctx, []Item{mk("hn", "filtered", 10)}, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE items SET score = -1, scored_points = 10 WHERE ext_id = 'filtered'`); err != nil {
		t.Fatal(err)
	}
	un, _ := s.Unscored(ctx, t0.Add(-time.Hour), 10)
	ids := map[string]int64{}
	var all []int64
	var scores []Score
	for _, it := range un {
		ids[it.ExtID] = it.ID
		all = append(all, it.ID)
		sc := 3
		if it.ExtID == "good" {
			sc = 7
		}
		scores = append(scores, Score{ID: it.ID, Score: sc})
	}
	if err := s.SaveScores(ctx, all, scores); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkDigestSent(ctx, Hourly, []int64{ids["sent"]}, t0); err != nil {
		t.Fatal(err)
	}
	digest.Points = 500
	later := []Item{mk("hn", "rising", 300), mk("hn", "flat", 50), mk("hn", "good", 500), mk("hn", "sent", 500), digest,
		mk("hn", "high", 600), mk("x", "x1", 5000), mk("hn", "filtered", 900)}
	if _, err := s.Insert(ctx, later, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	r := Rising{MinScore: 6, HNPoints: 200}
	if n, err := s.RescoreRising(ctx, r, t0.Add(time.Minute)); err != nil || n != 0 {
		t.Fatalf("items fetched before since must stay: %d %v", n, err)
	}
	if n, err := s.RescoreRising(ctx, Rising{MinScore: 6}, t0.Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("all thresholds off: %d %v", n, err)
	}
	if n, err := s.RescoreRising(ctx, r, t0.Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("want only the rising item queued: %d %v", n, err)
	}
	un, _ = s.Unscored(ctx, t0.Add(-time.Hour), 10)
	if len(un) != 1 || un[0].ExtID != "rising" || un[0].Points != 300 {
		t.Fatalf("unscored after rescore: %+v", un)
	}
	// Re-scored as urgent: it reaches the digest but never pings.
	if err := s.SaveScores(ctx, []int64{un[0].ID}, []Score{{ID: un[0].ID, Score: 10}}); err != nil {
		t.Fatal(err)
	}
	if urg, _ := s.PendingUrgent(ctx, PingRules{MinScore: 9}, t0.Add(-time.Hour), 10); len(urg) != 0 {
		t.Fatalf("re-scored item must not ping: %+v", urg)
	}
	if titles, _ := s.UrgentTitles(ctx, PingRules{MinScore: 9}, t0.Add(-time.Hour), t0.Add(-time.Hour)); len(titles) != 0 {
		t.Fatalf("re-scored item counted as pending ping: %v", titles)
	}
	got, _ := s.PendingDigest(ctx, false, 6, 0, t0.Add(-time.Hour), 10, 10)
	found := false
	for _, it := range got {
		found = found || it.ExtID == "rising"
	}
	if !found {
		t.Fatalf("re-scored item not in digest: %+v", got)
	}
	// Once only, even if it rises further after scoring low again.
	s.SaveScores(ctx, []int64{ids["rising"]}, []Score{{ID: ids["rising"], Score: 2}})
	s.Insert(ctx, []Item{mk("hn", "rising", 50)}, t0.Add(2*time.Hour))
	s.SaveScores(ctx, []int64{ids["rising"]}, []Score{{ID: ids["rising"], Score: 2}})
	s.Insert(ctx, []Item{mk("hn", "rising", 900)}, t0.Add(3*time.Hour))
	if n, err := s.RescoreRising(ctx, r, t0.Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("re-scored twice: %d %v", n, err)
	}
	// X likes have their own threshold.
	if n, err := s.RescoreRising(ctx, Rising{MinScore: 6, XLikes: 5000}, t0.Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("x item: %d %v", n, err)
	}
}

func TestCanonicalURL(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"https://www.Example.com/a/b/?utm_source=hn&utm_Medium=x&id=3&fbclid=z#comments", "example.com/a/b?id=3"},
		{"http://example.com/a/b?id=3", "example.com/a/b?id=3"},
		{"https://example.com:443/", "example.com"},
		{"https://example.com:8443/x", "example.com:8443/x"},
		{"https://example.com/x?b=2&a=1&ref_src=hn", "example.com/x?a=1&b=2"},
		{"https://gitlab.example/p/-/blob/f?ref=main", "gitlab.example/p/-/blob/f?ref=main"},
		{"https://example.com/x?UTM_SOURCE=a", "example.com/x"},
		{"https://example.com/Case/Path", "example.com/Case/Path"},
		{"https://example.com/app#/post/1", "example.com/app#/post/1"},
		{"https://example.com/app#!/post/1", "example.com/app#!/post/1"},
		{"https://example.com/x?a=1;b=2", "example.com/x?a=1;b=2"},
		{"https://example.com./x", "example.com/x"},
		{"https://[2001:db8::1]/x", "[2001:db8::1]/x"},
		{"https://www2.example.com/x", "www2.example.com/x"},
		{"https://x.com/alice/status/1", "x.com/alice/status/1"},
		{"ftp://example.com/x", ""},
		{"not a url", ""},
		{"", ""},
	} {
		if got := CanonicalURL(c.in); got != c.want {
			t.Errorf("CanonicalURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// dupOf returns the dup_of of the item, 0 if none.
func dupOf(t *testing.T, s *Store, source, extID string) int64 {
	t.Helper()
	var d sql.NullInt64
	if err := s.db.QueryRow(`SELECT dup_of FROM items WHERE source = ? AND ext_id = ?`, source, extID).Scan(&d); err != nil {
		t.Fatal(err)
	}
	return d.Int64
}

func TestInsertLinksSameStory(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	items := []Item{
		{Source: "feed", ExtID: "f1", Title: "Story", URL: "https://blog.example/post/"},
		{Source: "hn", ExtID: "1", Title: "Story (HN)", URL: "https://www.blog.example/post?utm_source=hn", DiscussURL: "https://news.ycombinator.com/item?id=1"},
		{Source: "lobsters", ExtID: "l1", Title: "Story (L)", URL: "http://blog.example/post#c", DiscussURL: "https://lobste.rs/s/l1"},
		{Source: "feed", ExtID: "f2", Title: "Same feed, same link", URL: "https://blog.example/post"},
		{Source: "x", ExtID: "m1", Title: "@bob: mention", URL: "https://blog.example/post", Mention: true},
		{Source: "x", ExtID: "a1", Title: "@acct: post", URL: "https://blog.example/post", Priority: PriorityDigest},
		{Source: "x", ExtID: "t1", Title: "@a: tweet 1", URL: "https://x.com/a/status/1"},
		{Source: "x", ExtID: "t2", Title: "@a: tweet 2", URL: "https://x.com/a/status/2"},
		{Source: "x", ExtID: "t3", Title: "@c: tweet 3", URL: "https://x.com/c/status/3"},
		{Source: "hn", ExtID: "3", Title: "HN on tweet 3", URL: "https://x.com/c/status/3"},
	}
	if n, err := s.Insert(ctx, items, now); err != nil || n != len(items) {
		t.Fatalf("insert: %d %v", n, err)
	}
	for _, c := range []struct {
		source, extID string
		dup           bool
	}{
		{"feed", "f1", false}, {"hn", "1", true}, {"lobsters", "l1", true},
		{"feed", "f2", false},                  // one source never merges its own items
		{"x", "m1", false}, {"x", "a1", false}, // mentions and digest items keep their own path
		{"x", "t1", false}, {"x", "t2", false}, // different tweets
		{"x", "t3", false}, {"hn", "3", true}, // HN post about a tweet
	} {
		if got := dupOf(t, s, c.source, c.extID) != 0; got != c.dup {
			t.Errorf("%s/%s: duplicate=%v, want %v", c.source, c.extID, got, c.dup)
		}
	}
	un, err := s.Unscored(ctx, now.Add(-time.Hour), 50)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range un {
		got = append(got, it.Source+"/"+it.ExtID)
		if it.ExtID == "f1" && it.DiscussURL != "https://news.ycombinator.com/item?id=1" {
			t.Errorf("first item should get the first discussion link, got %q", it.DiscussURL)
		}
	}
	if strings.Join(got, " ") != "feed/f1 feed/f2 x/m1 x/a1 x/t1 x/t2 x/t3" {
		t.Fatalf("unscored: %v", got)
	}

	// The HN item shows up as a digest item later: it is unlinked and scored.
	if _, err := s.Insert(ctx, []Item{{Source: "hn", ExtID: "1", Title: "Story (HN)", URL: "https://www.blog.example/post", Priority: PriorityDigest}}, now); err != nil {
		t.Fatal(err)
	}
	if dupOf(t, s, "hn", "1") != 0 {
		t.Fatal("digest item must be unlinked")
	}
}

func TestDuplicateScoredWhenFirstGivenUp(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	if _, err := s.Insert(ctx, []Item{{Source: "feed", ExtID: "1", Title: "a", URL: "https://e.example/a"}}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Insert(ctx, []Item{{Source: "hn", ExtID: "1", Title: "a", URL: "https://e.example/a"}}, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	since := now.Add(-time.Hour)
	if un, _ := s.Unscored(ctx, since, 10); len(un) != 1 || un[0].Source != "feed" {
		t.Fatalf("only the first item is scored: %v", un)
	}
	// The first item ages out of the window: the duplicate is scored itself.
	if un, _ := s.Unscored(ctx, now.Add(time.Minute), 10); len(un) != 1 || un[0].Source != "hn" {
		t.Fatalf("duplicate of an aged-out item: %v", un)
	}
	// The first item is given up: the duplicate is scored itself.
	for range MaxScoreAttempts {
		s.SaveScores(ctx, []int64{1}, nil)
	}
	if un, _ := s.Unscored(ctx, since, 10); len(un) != 1 || un[0].Source != "hn" {
		t.Fatalf("duplicate of a given-up item: %v", un)
	}
	// Once the first item has a score, the duplicate is not scored.
	s.db.Exec(`UPDATE items SET score = 5 WHERE id = 1`)
	if un, _ := s.Unscored(ctx, since, 10); len(un) != 0 {
		t.Fatalf("duplicate of a scored item: %v", un)
	}
	// The first item is pruned: the duplicate is scored itself.
	s.db.Exec(`DELETE FROM items WHERE id = 1`)
	if un, _ := s.Unscored(ctx, since, 10); len(un) != 1 || un[0].Source != "hn" {
		t.Fatalf("duplicate of a pruned item: %v", un)
	}
}

func TestDuplicateOnlyWithinWindow(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	if _, err := s.Insert(ctx, []Item{{Source: "feed", ExtID: "1", Title: "a", URL: "https://e.example/a"}}, now.Add(-DupWindow-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Insert(ctx, []Item{{Source: "feed", ExtID: "2", Title: "b", URL: "https://e.example/b"}}, now.Add(-DupWindow+time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Insert(ctx, []Item{{Source: "hn", ExtID: "1", Title: "a", URL: "https://e.example/a"}, {Source: "hn", ExtID: "2", Title: "b", URL: "https://e.example/b"}}, now); err != nil {
		t.Fatal(err)
	}
	if dupOf(t, s, "hn", "1") != 0 {
		t.Fatal("a re-post after DupWindow must stand on its own")
	}
	if dupOf(t, s, "hn", "2") == 0 {
		t.Fatal("a re-post within DupWindow must be linked")
	}
}

func TestNeverPingFirstItemDuplicateMayPing(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	items := []Item{
		{Source: "quiet", ExtID: "1", Title: "a", URL: "https://e.example/a"},
		{Source: "hn", ExtID: "1", Title: "a (HN)", URL: "https://e.example/a"},
		{Source: "quiet", ExtID: "2", Title: "b", URL: "https://e.example/b"},
		{Source: "quiet2", ExtID: "2", Title: "b (quiet2)", URL: "https://e.example/b"},
	}
	if _, err := s.Insert(ctx, items, now); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveScores(ctx, []int64{1, 3}, []Score{{ID: 1, Score: 10}, {ID: 3, Score: 10}}); err != nil {
		t.Fatal(err)
	}
	r := PingRules{MinScore: 9, NeverPing: []string{"quiet", "quiet2"}}
	urg, err := s.PendingUrgent(ctx, r, now.Add(-time.Hour), 10)
	if err != nil || len(urg) != 1 || urg[0].ID != 1 {
		t.Fatalf("story also on HN may ping, one only on never_ping sources may not: %v %+v", err, urg)
	}
}

// ScoreBatch (like Unscored) leaves out a duplicate while its first item
// is still to be scored.
func TestScoreBatchSkipsDuplicates(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	s.Insert(ctx, []Item{{Source: "hn", ExtID: "1", Title: "a", URL: "https://e.com/story"}}, now)
	s.Insert(ctx, []Item{{Source: "lwn", ExtID: "2", Title: "a", URL: "https://www.e.com/story?utm_source=x"}}, now)
	b, err := s.ScoreBatch(ctx, now.Add(-time.Hour), 10)
	if err != nil || len(b) != 1 || b[0].Source != "hn" {
		t.Fatalf("want only the first item, got %+v (%v)", b, err)
	}
}

func TestFeedbackVotes(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	items := []Item{{Source: "a", ExtID: "1", Title: "one", URL: "u1"}, {Source: "a", ExtID: "2", Title: "two", URL: "u2"}, {Source: "a", ExtID: "3", Title: "three", URL: "u3"}}
	if _, err := s.Insert(ctx, items, now); err != nil {
		t.Fatal(err)
	}
	// Message 10 is a ping of item 1, message 11 a digest part with 2 and 3.
	if err := s.RecordMessage(ctx, Sent{MessageID: 10, Items: []int64{1}}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordMessage(ctx, Sent{MessageID: 11, Items: []int64{2, 3, 3}}, now); err != nil {
		t.Fatal(err)
	}
	votes := []Vote{
		{MessageID: 10, Value: -1, At: now},
		{MessageID: 10, Value: 1, At: now.Add(time.Minute)}, // later vote wins
		{MessageID: 11, Value: -1, At: now.Add(2 * time.Minute)},
		{MessageID: 99, Value: 1, At: now}, // unknown message
	}
	for range 2 { // applying the same votes twice changes nothing
		if res, _, err := s.ApplyVotes(ctx, votes, 3); err != nil || fmt.Sprint(res) != fmt.Sprint([]VoteResult{VoteApplied, VoteApplied, VoteApplied, VoteUnknown}) {
			t.Fatalf("apply: res=%v err=%v", res, err)
		}
		liked, disliked, err := s.Feedback(ctx, 10)
		if err != nil || fmt.Sprint(liked) != "[one]" || fmt.Sprint(disliked) != "[three two]" {
			t.Fatalf("liked=%q disliked=%q err=%v", liked, disliked, err)
		}
	}
	if _, disliked, _ := s.Feedback(ctx, 1); len(disliked) != 1 {
		t.Fatalf("limit not applied: %q", disliked)
	}
	// A vote on a message with more than maxItems items is ignored.
	if res, _, err := s.ApplyVotes(ctx, []Vote{{MessageID: 11, Value: 1, At: now.Add(time.Hour)}}, 1); err != nil || len(res) != 1 || res[0] != VoteTooMany {
		t.Fatalf("large message: res=%v err=%v", res, err)
	}
	if _, disliked, _ := s.Feedback(ctx, 10); fmt.Sprint(disliked) != "[three two]" {
		t.Fatalf("vote on large message applied: %q", disliked)
	}
	// A withdrawn reaction removes the vote.
	if _, _, err := s.ApplyVotes(ctx, []Vote{{MessageID: 11, Value: 0, At: now}}, 3); err != nil {
		t.Fatal(err)
	}
	if liked, disliked, _ := s.Feedback(ctx, 10); len(liked) != 1 || len(disliked) != 0 {
		t.Fatalf("withdraw: liked=%q disliked=%q", liked, disliked)
	}
	if _, _, err := s.ApplyVotes(ctx, []Vote{{MessageID: 10, Value: 2}}, 3); err == nil {
		t.Fatal("bad vote accepted")
	}
	// Message records go after Retention, votes after FeedbackRetention.
	if _, err := s.Prune(ctx, now.Add(Retention+time.Hour)); err != nil {
		t.Fatal(err)
	}
	if liked, _, _ := s.Feedback(ctx, 10); fmt.Sprint(liked) != "[one]" {
		t.Fatalf("vote pruned too early: %q", liked)
	}
	if res, _, _ := s.ApplyVotes(ctx, []Vote{{MessageID: 10, Value: -1, At: now}}, 3); len(res) != 1 || res[0] != VoteUnknown {
		t.Fatal("message record not pruned")
	}
	if _, err := s.Prune(ctx, now.Add(FeedbackRetention+time.Hour)); err != nil {
		t.Fatal(err)
	}
	if liked, _, _ := s.Feedback(ctx, 10); len(liked) != 0 {
		t.Fatalf("old vote not pruned: %q", liked)
	}
}

func TestFeedbackLineVotes(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	var items []Item
	for _, t := range []string{"one", "two", "three", "four", "five"} {
		items = append(items, Item{Source: "a", ExtID: t, Title: t, URL: "u/" + t})
	}
	if _, err := s.Insert(ctx, items, now); err != nil {
		t.Fatal(err)
	}
	// Message 20: line 1 shows items 1 and 2 (one story), line 2 item 3,
	// line 3 item 4; message 21 is a ping without lines.
	if err := s.RecordMessage(ctx, Sent{MessageID: 20, Items: []int64{1, 2, 3, 4}, Lines: [][]int64{{1, 2}, {3}, {4}}, Parts: 1}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordMessage(ctx, Sent{MessageID: 21, Items: []int64{5}}, now); err != nil {
		t.Fatal(err)
	}
	votes := []Vote{
		{MessageID: 20, Value: 1, At: now, Lines: []int{1, 3, 9}},             // 9: out of range
		{MessageID: 20, Value: -1, At: now.Add(time.Minute), Lines: []int{3}}, // later vote wins
		{MessageID: 20, Value: 1, At: now, Lines: []int{0, 4}},                // no such lines
		{MessageID: 21, Value: 1, At: now, Lines: []int{1}},                   // the ping has no lines
		{MessageID: 99, Value: 1, At: now, Lines: []int{1}},                   // unknown message
	}
	want := fmt.Sprint([]VoteResult{VoteApplied, VoteApplied, VoteNoLine, VoteNoLine, VoteUnknown})
	for range 2 { // applying the same votes twice changes nothing
		// maxItems 1 only limits votes on whole messages.
		res, ignored, err := s.ApplyVotes(ctx, votes, 1)
		if err != nil || fmt.Sprint(res) != want || ignored != 4 {
			t.Fatalf("apply: res=%v ignored=%d err=%v", res, ignored, err)
		}
		liked, disliked, err := s.Feedback(ctx, 10)
		if err != nil || fmt.Sprint(liked) != "[two one]" || fmt.Sprint(disliked) != "[four]" {
			t.Fatalf("liked=%q disliked=%q err=%v", liked, disliked, err)
		}
	}
	if _, _, err := s.ApplyVotes(ctx, []Vote{{MessageID: 20, Value: 0, Lines: []int{1}}}, 3); err == nil {
		t.Fatal("withdrawn line vote accepted")
	}
	// Lines are pruned with their messages.
	if _, err := s.Prune(ctx, now.Add(Retention+time.Hour)); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sent_lines`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("sent_lines left: %d err=%v", n, err)
	}
}

func TestOpenAddsFeedbackTables(t *testing.T) {
	// Databases from before #82 (no feedback tables) and before #107 (no
	// sent_lines) get the missing tables.
	for _, upTo := range []string{"CREATE TABLE IF NOT EXISTS sent_messages", "CREATE TABLE IF NOT EXISTS sent_lines"} {
		path := filepath.Join(t.TempDir(), "old.db")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(schema[:strings.Index(schema, upTo)]); err != nil {
			t.Fatal(err)
		}
		db.Close()
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RecordMessage(context.Background(), Sent{MessageID: 1, Items: []int64{1}, Lines: [][]int64{{1}}, Parts: 1}, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Feedback(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
}

func TestApplyVotesLatestDigest(t *testing.T) {
	// A database from before #109: sent_messages without parts, with a
	// message recorded then (a ping or a digest part: unknown).
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(schema, "\tparts      INTEGER,\n", "", 1)
	old = strings.ReplaceAll(old, "\tdigest_id  INTEGER,\n", "")
	if strings.Count(schema, "digest_id")-strings.Count(old, "digest_id") != 2 || strings.Contains(old, "parts") {
		t.Fatal("parts or digest_id columns not found in schema")
	}
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	if _, err := db.Exec(old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sent_messages (message_id, item_id, sent_at) VALUES (5, 1, ?)`, now.Unix()); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	var items []Item
	for _, t := range []string{"one", "two", "three", "four", "five", "six"} {
		items = append(items, Item{Source: "a", ExtID: t, Title: t, URL: "u/" + t})
	}
	if _, err := s.Insert(ctx, items, now); err != nil {
		t.Fatal(err)
	}
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	for _, r := range []struct {
		mid   int64
		ids   []int64
		parts int
		at    time.Time
	}{
		{10, []int64{1, 2}, 1, at(10)}, // digest of one message
		{11, []int64{3}, 0, at(20)},    // ping
		{12, []int64{4}, 2, at(30)},    // digest of two messages
		{13, []int64{5}, 2, at(30)},
		{14, []int64{6}, 1, at(40)}, // digest of one message
	} {
		var lines [][]int64
		for _, id := range r.ids {
			lines = append(lines, []int64{id})
		}
		if err := s.RecordMessage(ctx, Sent{MessageID: r.mid, Items: r.ids, Lines: lines, Parts: r.parts}, r.at); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RecordMessage(ctx, Sent{MessageID: 15, Items: []int64{1}, Parts: -1}, at(50)); err == nil {
		t.Fatal("negative parts accepted")
	}
	votes := []Vote{
		{Value: 1, At: at(5), Lines: []int{1}, Latest: true},                                        // latest: the old message
		{Value: 1, At: at(25), Lines: []int{2}, Latest: true},                                       // 10 (the ping is skipped): two
		{MessageID: 11, Value: 1, At: at(26), Lines: []int{1}, Latest: true},                        // MessageID ignored: 10, one
		{Value: -1, At: at(35), Lines: []int{1}, Latest: true},                                      // split digest
		{Value: -1, At: at(39), Lines: []int{3}, Latest: true},                                      // still split: no line 3 checked
		{Value: -1, At: at(40), Lines: []int{1, 2}, Latest: true},                                   // 14, sent the same second: six; 2 out of range
		{Value: 1, At: now.Add(-time.Minute), Lines: []int{1}, Latest: true},                        // nothing before
		{MessageID: 10, Value: -1, At: at(45), Lines: []int{1}},                                     // replies unchanged: one
		{Value: 1, At: at(40).Add(LatestDigestWindow), Lines: []int{1}, Latest: true},               // 14, exactly 24h old: six
		{Value: 1, At: at(40).Add(LatestDigestWindow + time.Second), Lines: []int{1}, Latest: true}, // older: none
	}
	want := fmt.Sprint([]VoteResult{VoteNoDigest, VoteApplied, VoteApplied, VoteSplitDigest, VoteSplitDigest, VoteApplied, VoteNoDigest, VoteApplied, VoteApplied, VoteNoDigest})
	for range 2 { // applying the same votes twice changes nothing
		res, ignored, err := s.ApplyVotes(ctx, votes, 3)
		if err != nil || fmt.Sprint(res) != want || ignored != 1 {
			t.Fatalf("apply: res=%v ignored=%d err=%v", res, ignored, err)
		}
		liked, disliked, err := s.Feedback(ctx, 10)
		if err != nil || fmt.Sprint(liked) != "[six two]" || fmt.Sprint(disliked) != "[one]" {
			t.Fatalf("liked=%q disliked=%q err=%v", liked, disliked, err)
		}
	}
	if _, _, err := s.ApplyVotes(ctx, []Vote{{Value: 1, At: at(45), Latest: true}}, 3); err == nil {
		t.Fatal("latest-digest vote without lines accepted")
	}
}

// Digests sent since #113 number their lines straight through all their
// messages: a numbered vote replying to any of them, or without a reply,
// picks lines of the whole digest. Messages recorded before (no digest_id
// column yet, or digest 0) keep numbers per message.
func TestApplyVotesDigestLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.ReplaceAll(schema, "\tdigest_id  INTEGER,\n", "")
	if strings.Contains(old, "digest_id") {
		t.Fatal("digest_id columns not found in schema")
	}
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	if _, err := db.Exec(old); err != nil {
		t.Fatal(err)
	}
	// Before #113: a digest of two messages 10 and 11, each with line 1.
	for _, r := range [][2]int64{{10, 1}, {11, 2}} {
		if _, err := db.Exec(`INSERT INTO sent_messages (message_id, item_id, sent_at, parts) VALUES (?, ?, ?, 2)`, r[0], r[1], at(0).Unix()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO sent_lines (message_id, line, item_id, sent_at) VALUES (?, 1, ?, ?)`, r[0], r[1], at(0).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	var items []Item
	for i := 1; i <= 9; i++ {
		items = append(items, Item{Source: "a", ExtID: fmt.Sprint(i), Title: fmt.Sprint("t", i), URL: fmt.Sprint("u/", i)})
	}
	if _, err := s.Insert(ctx, items, now); err != nil {
		t.Fatal(err)
	}
	// Digest 20 of three messages: 20 has lines 1 (items 3, 4) and 2 (5),
	// 21 lines 3 (6) and 4 (7), 22 line 5 (8). Then a ping, 23.
	for _, m := range []Sent{
		{MessageID: 20, Items: []int64{3, 4, 5}, Lines: [][]int64{{3, 4}, {5}}, Parts: 3, Digest: 20},
		{MessageID: 21, Items: []int64{6, 7}, Lines: [][]int64{{6}, {7}}, LinesBefore: 2, Parts: 3, Digest: 20},
		{MessageID: 22, Items: []int64{8}, Lines: [][]int64{{8}}, LinesBefore: 4, Parts: 3, Digest: 20},
		{MessageID: 23, Items: []int64{9}},
	} {
		if err := s.RecordMessage(ctx, m, at(10)); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []Sent{
		{MessageID: 30, Items: []int64{1}, Digest: 30},                                      // digest id on a ping
		{MessageID: 30, Items: []int64{1}, Lines: [][]int64{{1}}, LinesBefore: 1, Parts: 2}, // numbered on without a digest id
		{MessageID: 30, Items: []int64{1}, Parts: 2, Digest: -1},
		{MessageID: 30, Items: []int64{1}, Parts: 2, Digest: 30, LinesBefore: -1},
	} {
		if err := s.RecordMessage(ctx, bad, at(10)); err == nil {
			t.Fatalf("bad message accepted: %+v", bad)
		}
	}
	votes := []Vote{
		{MessageID: 11, Value: 1, At: at(1), Lines: []int{1}},                                       // old digest, reply: 11's line 1: t2
		{Value: 1, At: at(5), Lines: []int{1}, Latest: true},                                        // old split digest: ignored
		{MessageID: 22, Value: 1, At: at(11), Lines: []int{1, 4}},                                   // line 1 of 20 by reply to 22: t3 t4; t7
		{MessageID: 20, Value: -1, At: at(12), Lines: []int{5, 6}},                                  // line 5 of 22: t8; 6 out of range
		{Value: -1, At: at(13), Lines: []int{3}, Latest: true},                                      // split digest 20 (ping 23 skipped): t6
		{MessageID: 23, Value: 1, At: at(14), Lines: []int{1}},                                      // the ping has no lines
		{Value: 1, At: at(14), Lines: []int{9}, Latest: true},                                       // digest 20 has no line 9
		{MessageID: 21, Value: 1, At: at(15), Lines: []int{2}},                                      // t5
		{Value: 1, At: at(10).Add(LatestDigestWindow + time.Second), Lines: []int{1}, Latest: true}, // too old
	}
	want := fmt.Sprint([]VoteResult{VoteApplied, VoteSplitDigest, VoteApplied, VoteApplied, VoteApplied, VoteNoLine, VoteNoLine, VoteApplied, VoteNoDigest})
	for range 2 { // applying the same votes twice changes nothing
		res, ignored, err := s.ApplyVotes(ctx, votes, 3)
		if err != nil || fmt.Sprint(res) != want || ignored != 3 {
			t.Fatalf("apply: res=%v ignored=%d err=%v", res, ignored, err)
		}
		liked, disliked, err := s.Feedback(ctx, 20)
		if err != nil || fmt.Sprint(liked) != "[t5 t7 t4 t3 t2]" || fmt.Sprint(disliked) != "[t6 t8]" {
			t.Fatalf("liked=%q disliked=%q err=%v", liked, disliked, err)
		}
	}
	// Two digests: numbers never mix.
	if err := s.RecordMessage(ctx, Sent{MessageID: 40, Items: []int64{1}, Lines: [][]int64{{1}}, Parts: 1, Digest: 40}, at(20)); err != nil {
		t.Fatal(err)
	}
	res, _, err := s.ApplyVotes(ctx, []Vote{{Value: -1, At: at(21), Lines: []int{2}, Latest: true}, {MessageID: 21, Value: -1, At: at(21), Lines: []int{2}}}, 3)
	if err != nil || fmt.Sprint(res) != fmt.Sprint([]VoteResult{VoteNoLine, VoteApplied}) {
		t.Fatalf("second digest: res=%v err=%v", res, err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sent_lines WHERE digest_id IS NULL`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("old lines changed: %d err=%v", n, err)
	}
}

// TestConcurrentProcesses runs the feedback unit's writes (ApplyVotes reads
// before it writes) against a poll's writes on another connection, as two
// processes do: none may fail with SQLITE_BUSY.
func TestConcurrentProcesses(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "t.db")
	poll, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer poll.Close()
	fb, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	if _, err := poll.Insert(ctx, []Item{{Source: "a", ExtID: "0", Title: "zero", URL: "u0"}}, now); err != nil {
		t.Fatal(err)
	}
	if err := poll.RecordMessage(ctx, Sent{MessageID: 1, Items: []int64{1}, Lines: [][]int64{{1}}, Parts: 1}, now); err != nil {
		t.Fatal(err)
	}
	const rounds = 100
	errs := make(chan error, 2)
	go func() {
		for i := range rounds {
			it := Item{Source: "a", ExtID: fmt.Sprint(i + 1), Title: "t", URL: fmt.Sprint("u", i+1)}
			if _, err := poll.Insert(ctx, []Item{it}, now); err != nil {
				errs <- fmt.Errorf("insert %d: %w", i, err)
				return
			}
			if err := poll.SaveScores(ctx, []int64{1}, []Score{{ID: 1, Score: i % 10}}); err != nil {
				errs <- fmt.Errorf("save scores %d: %w", i, err)
				return
			}
		}
		errs <- nil
	}()
	go func() {
		for i := range rounds {
			votes := []Vote{{MessageID: 1, Value: 1 - 2*(i%2), At: now}, {Value: 1, At: now, Lines: []int{1}, Latest: true}}
			if res, _, err := fb.ApplyVotes(ctx, votes, 3); err != nil || res[0] != VoteApplied || res[1] != VoteApplied {
				errs <- fmt.Errorf("apply votes %d: res=%v err=%w", i, res, err)
				return
			}
		}
		errs <- nil
	}()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

func TestDigestSources(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 24, 15, 0, 0, 0, time.UTC)
	s.Insert(ctx, []Item{
		{Source: "a", ExtID: "1", Title: "daily a", URL: "https://e/1"},
		{Source: "a", ExtID: "2", Title: "hourly a", URL: "https://e/2"},
		{Source: "b", ExtID: "3", Title: "hourly b", URL: "https://e/3"},
		{Source: "b", ExtID: "4", Title: "old b", URL: "https://e/4"},
		{Source: "b", ExtID: "5", Title: "pending b", URL: "https://e/5"},
	}, now)
	un, _ := s.Unscored(ctx, now.Add(-time.Hour), 10)
	s.MarkDigestSent(ctx, Daily, []int64{un[0].ID}, now)
	s.MarkDigestSent(ctx, Hourly, []int64{un[1].ID, un[2].ID}, now)
	s.MarkDigestSent(ctx, Daily, []int64{un[1].ID}, now) // recap: shown twice, counted once
	s.MarkDigestSent(ctx, Daily, []int64{un[3].ID}, now.Add(-48*time.Hour))
	since := now.Add(-24 * time.Hour)
	if got, err := s.DigestSources(ctx, false, since); err != nil || len(got) != 2 || got["a"] != 2 || got["b"] != 1 {
		t.Fatalf("both kinds: %v %v", got, err)
	}
	if got, err := s.DigestSources(ctx, true, since); err != nil || len(got) != 1 || got["a"] != 2 {
		t.Fatalf("recap, dailies only: %v %v", got, err)
	}
	// Repeats count as done but not as shown, per kind: "pending b" is a
	// repeat in an hourly, then shown in a (recap) daily.
	if err := s.MarkDigest(ctx, Hourly, nil, []int64{un[4].ID}, now); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.DigestSources(ctx, false, since); got["b"] != 1 {
		t.Fatalf("hourly repeat counted: %v", got)
	}
	if d, _ := s.PendingDigest(ctx, false, 0, 0, since, 10, 10); len(d) != 0 {
		t.Fatalf("repeat still pending: %+v", d)
	}
	if err := s.MarkDigest(ctx, Daily, []int64{un[4].ID}, []int64{un[0].ID}, now); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.DigestSources(ctx, true, since); got["a"] != 1 || got["b"] != 1 {
		t.Fatalf("recap after daily repeat of a and show of b: %v", got)
	}
	// An item both shown and a repeat was shown.
	if err := s.MarkDigest(ctx, Daily, []int64{un[0].ID}, []int64{un[0].ID}, now); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.DigestSources(ctx, true, since); got["a"] != 2 {
		t.Fatalf("shown and repeat not counted as shown: %v", got)
	}
}

func TestSaveScoresKeepsReason(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Insert(ctx, []Item{{Source: "a", ExtID: "1", Title: "one", URL: "https://e/1"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"first", "second"} { // a new score brings its own reason
		if err := s.SaveScores(ctx, []int64{1}, []Score{{ID: 1, Score: 5, Reason: want}}); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := s.db.QueryRow(`SELECT score_reason FROM items WHERE id = 1`).Scan(&got); err != nil || got != want {
			t.Fatalf("reason %q, want %q: %v", got, want, err)
		}
	}
}

// votedItem returns the copy of an item kept with its vote.
func votedItem(t *testing.T, s *Store, title string) (vote int, copied string) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT vote, COALESCE(source || '|' || url || '|' || author || '|' || text || '|' || published_at || '|' || fetched_at ||
		'|' || priority || '|' || mention || '|' || score || '|' || duplicate || '|' || steering || '|' || COALESCE(near_miss_at, 0), 'none') FROM feedback WHERE title = ?`, title).Scan(&vote, &copied); err != nil {
		t.Fatal(err)
	}
	return vote, copied
}

func TestVoteKeepsItem(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Unix(1_800_000_000, 0)
	it := Item{Source: "x", ExtID: "1", Title: "T", URL: "https://x.com/a/1", Author: "a", Text: "text (likes 1)", Published: now.Add(-time.Hour), Mention: true, Metrics: true, Points: 1}
	if _, err := s.Insert(ctx, []Item{it}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveScores(ctx, []int64{1}, []Score{{ID: 1, Score: 7, Duplicate: true}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordMessage(ctx, Sent{MessageID: 5, Items: []int64{1}, Lines: [][]int64{{1}}, Parts: 1, Digest: 5}, now); err != nil {
		t.Fatal(err)
	}
	apply := func(v Vote) {
		t.Helper()
		if _, _, err := s.ApplyVotes(ctx, []Vote{v}, 3); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MarkNearMisses(ctx, []int64{1}, now); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("x|https://x.com/a/1|a|text (likes 1)|%d|%d||1|7|1|0|%d", now.Add(-time.Hour).Unix(), now.Unix(), now.Unix())
	apply(Vote{MessageID: 5, Value: 1, At: now})
	if v, got := votedItem(t, s, "T"); v != 1 || got != want {
		t.Fatalf("vote %d, copy %q, want %q", v, got, want)
	}
	// The item changes, then a new vote on its line: only the vote changes.
	it.Text, it.Points = "text (likes 9)", 9
	if _, err := s.Insert(ctx, []Item{it}, now); err != nil {
		t.Fatal(err)
	}
	apply(Vote{MessageID: 5, Value: -1, Lines: []int{1}, At: now})
	if v, got := votedItem(t, s, "T"); v != -1 || got != want {
		t.Fatalf("after a second vote: %d, copy %q", v, got)
	}
	if n, err := s.Prune(ctx, now.Add(Retention+time.Hour)); err != nil || n != 1 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if v, got := votedItem(t, s, "T"); v != -1 || got != want {
		t.Fatalf("after pruning the item: %d, copy %q", v, got)
	}
}

func TestMigrateFillsVotedItems(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		oldFeedback(t),
		`INSERT INTO items (id, source, ext_id, title, url, fetched_at, score) VALUES (1, 'hn', '1', 'here', 'https://e', 9, 6)`,
		`INSERT INTO feedback (item_id, title, vote, voted_at) VALUES (1, 'here', 1, 10), (2, 'gone', -1, 10)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v, got := votedItem(t, s, "here"); v != 1 || got != "hn|https://e|||0|9||0|6|0|0|0" {
		t.Errorf("vote %d, copy %q", v, got)
	}
	if v, got := votedItem(t, s, "gone"); v != -1 || got != "none" {
		t.Errorf("vote %d, copy %q", v, got)
	}
}

// A digest part that shows only near misses has lines but no items: votes on
// its lines count, a vote on the whole message does not.
func TestApplyVotesLinesOnly(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	if _, err := s.Insert(ctx, []Item{{Source: "a", ExtID: "1", Title: "one", URL: "https://e/1"}, {Source: "a", ExtID: "2", Title: "near", URL: "https://e/2"}}, now); err != nil {
		t.Fatal(err)
	}
	for _, m := range []Sent{
		{MessageID: 10, Items: []int64{1}, Lines: [][]int64{{1}}, Parts: 2, Digest: 10},
		{MessageID: 11, Lines: [][]int64{{2}}, LinesBefore: 1, Parts: 2, Digest: 10},
	} {
		if err := s.RecordMessage(ctx, m, now); err != nil {
			t.Fatal(err)
		}
	}
	res, _, err := s.ApplyVotes(ctx, []Vote{{MessageID: 11, Value: 1, At: now}, {MessageID: 11, Value: -1, At: now, Lines: []int{1, 2}}}, 3)
	if err != nil || res[0] != VoteUnknown || res[1] != VoteApplied {
		t.Fatalf("%v %v", res, err)
	}
	if liked, disliked, err := s.Feedback(ctx, 10); err != nil || len(liked) != 0 || len(disliked) != 2 {
		t.Fatalf("liked %q, disliked %q, %v", liked, disliked, err)
	}
}

func TestSaveRunDeletesOldOnes(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Unix(1_800_000_000, 0)
	for _, start := range []time.Time{now.Add(-RunRetention - time.Second), now.Add(-RunRetention), now} {
		if err := s.SaveRun(ctx, Run{Kind: "poll", Start: start, Duration: 1500 * time.Millisecond, Result: RunOK}, now); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := s.Runs(ctx, time.Unix(0, 0))
	if err != nil || len(runs) != 2 || !runs[0].Start.Equal(now.Add(-RunRetention)) || runs[1].Duration != 1500*time.Millisecond {
		t.Fatalf("%+v %v", runs, err)
	}
}

// Which posts of always-digest accounts reach a digest, and count as waiting
// for one.
func TestAlwaysMinScore(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	var items []Item
	for _, title := range []string{"below", "at", "above", "unscored", "given up", "retried out", "mention", "news below", "news"} {
		it := Item{Source: "x", ExtID: title, Title: title, URL: "https://x.com/a/" + title, Priority: PriorityDigest, Mention: title == "mention"}
		if strings.HasPrefix(title, "news") {
			it.Source, it.Priority = "hn", ""
		}
		items = append(items, it)
	}
	if _, err := s.Insert(ctx, items, now); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveScores(ctx, nil, []Score{{ID: 1, Score: 2}, {ID: 2, Score: 3}, {ID: 3, Score: 4}, {ID: 7, Score: 1}, {ID: 8, Score: 5}, {ID: 9, Score: 6}}); err != nil {
		t.Fatal(err)
	}
	for range MaxScoreAttempts {
		if err := s.SaveScores(ctx, []int64{5}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for range MaxScoreRetries {
		if err := s.CountScoreRetry(ctx, []int64{6}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		alwaysMin, limit int
		want             string
	}{
		{0, 30, "above at below mention unscored given up retried out news"},
		{3, 30, "above at mention given up retried out news"},
		{4, 30, "above mention given up retried out news"},
		{3, 2, "above at news"}, // posts below the minimum take no place
	} {
		got, err := s.PendingDigest(ctx, false, 6, tc.alwaysMin, now.Add(-time.Hour), 80, tc.limit)
		if err != nil {
			t.Fatal(err)
		}
		var titles []string
		for _, it := range got {
			titles = append(titles, it.Title)
		}
		if strings.Join(titles, " ") != tc.want {
			t.Errorf("minimum %d, limit %d: %q, want %q", tc.alwaysMin, tc.limit, titles, tc.want)
		}
		if c, err := s.Counts(ctx, PingRules{MinScore: 9}, 6, tc.alwaysMin, now); tc.limit == 30 && (err != nil || c.PendingDigests != len(got)) {
			t.Errorf("minimum %d: %d waiting, want %d (%v)", tc.alwaysMin, c.PendingDigests, len(got), err)
		}
	}
}

func TestItemText(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Insert(ctx, []Item{{Source: "x", ExtID: "5", Title: "t", Text: "body"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if text, ok, err := s.ItemText(ctx, "x", "5"); text != "body" || !ok || err != nil {
		t.Errorf("stored: %q %v %v", text, ok, err)
	}
	for _, k := range [][2]string{{"x", "6"}, {"hn", "5"}} {
		if text, ok, err := s.ItemText(ctx, k[0], k[1]); text != "" || ok || err != nil {
			t.Errorf("%v: %q %v %v", k, text, ok, err)
		}
	}
}
