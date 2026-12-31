// Package store persists news items and small key/value state in SQLite.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

// Item is one news entry from any source.
type Item struct {
	ID         int64
	Source     string // e.g. "hn", "lobsters", "x"
	ExtID      string // source-specific unique id
	Title      string
	URL        string
	DiscussURL string
	Author     string
	Text       string // short plain-text context for the model
	Published  time.Time
	// OriginalPublished is set for reposts: when the reposted post was
	// published (Published is the repost's time). It only limits pings.
	OriginalPublished time.Time
	Score             int
	Summary           string
	Priority          string // "", PriorityDigest
	Mention           bool   // an X mention of the reader; pinged only per PingRules
	// Engagement, for sources that report it (Metrics set): HN points and
	// comments; X likes (Points), replies (Comments) and reposts. A later
	// fetch can raise them and update Text, never lower them (see Insert).
	Metrics  bool
	Points   int
	Comments int
	Reposts  int
}

// Item priorities: digest items always reach the digest.
const PriorityDigest = "digest"

// rank orders priorities so an item never loses one it already has.
const rank = `CASE %s WHEN 'digest' THEN 1 ELSE 0 END`

// ScoreFiltered is the score of an item filter.drop matched: it was never
// shown to the model, never pings and never reaches the digest (model scores
// are 0..10).
const ScoreFiltered = -1

// Score is the model's rating of one item.
type Score struct {
	ID      int64
	Score   int
	Summary string
	// Reason is the model's short reason for the score. It is kept only for
	// looking up odd scores: it is model text about untrusted input, so never
	// log it or send it to the model.
	Reason    string
	Duplicate bool
	// Steering: the item's text tries to instruct the rater; it never pings.
	Steering bool
}

const schema = `
CREATE TABLE IF NOT EXISTS items (
	id             INTEGER PRIMARY KEY,
	source         TEXT    NOT NULL,
	ext_id         TEXT    NOT NULL,
	title          TEXT    NOT NULL,
	url            TEXT    NOT NULL,
	discuss_url    TEXT    NOT NULL DEFAULT '',
	author         TEXT    NOT NULL DEFAULT '',
	text           TEXT    NOT NULL DEFAULT '',
	published_at   INTEGER NOT NULL DEFAULT 0,
	original_published_at INTEGER NOT NULL DEFAULT 0,
	fetched_at     INTEGER NOT NULL,
	score          INTEGER,
	summary        TEXT    NOT NULL DEFAULT '',
	duplicate      INTEGER NOT NULL DEFAULT 0,
	score_attempts INTEGER NOT NULL DEFAULT 0,
	score_retries  INTEGER NOT NULL DEFAULT 0,
	urgent_sent_at INTEGER,
	urgent_rejected INTEGER NOT NULL DEFAULT 0,
	ping_checks    INTEGER NOT NULL DEFAULT 0,
	digest_sent_at INTEGER,
	hourly_sent_at INTEGER,
	digest_repeat  INTEGER NOT NULL DEFAULT 0,
	hourly_repeat  INTEGER NOT NULL DEFAULT 0,
	priority       TEXT    NOT NULL DEFAULT '',
	mention        INTEGER NOT NULL DEFAULT 0,
	points         INTEGER,
	comments       INTEGER,
	reposts        INTEGER,
	scored_points  INTEGER,
	rescored       INTEGER NOT NULL DEFAULT 0,
	canon_url      TEXT    NOT NULL DEFAULT '',
	dup_of         INTEGER,
	steering       INTEGER NOT NULL DEFAULT 0,
	near_miss_at   INTEGER,
	score_reason   TEXT    NOT NULL DEFAULT '',
	UNIQUE (source, ext_id)
);
CREATE INDEX IF NOT EXISTS items_fetched ON items (fetched_at);
CREATE TABLE IF NOT EXISTS kv (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS sent_messages (
	message_id INTEGER NOT NULL,
	item_id    INTEGER NOT NULL,
	sent_at    INTEGER NOT NULL,
	parts      INTEGER,
	digest_id  INTEGER,
	PRIMARY KEY (message_id, item_id)
);
CREATE INDEX IF NOT EXISTS sent_messages_sent ON sent_messages (sent_at);
CREATE TABLE IF NOT EXISTS sent_lines (
	message_id INTEGER NOT NULL,
	line       INTEGER NOT NULL,
	item_id    INTEGER NOT NULL,
	sent_at    INTEGER NOT NULL,
	digest_id  INTEGER,
	PRIMARY KEY (message_id, line, item_id)
);
CREATE INDEX IF NOT EXISTS sent_lines_sent ON sent_lines (sent_at);
CREATE TABLE IF NOT EXISTS feedback (
	item_id  INTEGER PRIMARY KEY,
	title    TEXT    NOT NULL,
	vote     INTEGER NOT NULL CHECK (vote IN (-1, 1)),
	voted_at INTEGER NOT NULL,
	source       TEXT,
	url          TEXT,
	author       TEXT,
	text         TEXT,
	published_at INTEGER,
	fetched_at   INTEGER,
	priority     TEXT,
	mention      INTEGER,
	score        INTEGER,
	duplicate    INTEGER,
	steering     INTEGER,
	near_miss_at INTEGER
);
CREATE TABLE IF NOT EXISTS runs (
	id            INTEGER PRIMARY KEY,
	kind          TEXT    NOT NULL,
	started_at    INTEGER NOT NULL,
	duration_ms   INTEGER NOT NULL,
	result        TEXT    NOT NULL,
	new_items     INTEGER NOT NULL,
	scored        INTEGER NOT NULL,
	waiting       INTEGER NOT NULL,
	held          INTEGER NOT NULL,
	calls         INTEGER NOT NULL,
	input_tokens  INTEGER NOT NULL,
	output_tokens INTEGER NOT NULL,
	cost_usd      REAL    NOT NULL
);
CREATE INDEX IF NOT EXISTS runs_started ON runs (started_at);`

// voteItem are the item's columns a vote keeps, as they were when the reader
// voted, so it can be replayed after the item was pruned. Except for title
// they are NULL for votes of older versions whose item was gone already.
const voteItem = `title, source, url, author, text, published_at, fetched_at, priority, mention, score, duplicate, steering, near_miss_at`

// insertVote (args: vote, time) stores a vote for each item selected by the
// FROM clause that follows; end it with onRevote.
const (
	insertVote = `INSERT INTO feedback (item_id, vote, voted_at, ` + voteItem + `) SELECT i.id, ?, ?, ` + voteItem
	onRevote   = ` ON CONFLICT (item_id) DO UPDATE SET vote = excluded.vote, voted_at = excluded.voted_at`
)

// DupWindow is how far back Insert looks for the first item of a story: a
// link seen again after that is a re-post with new discussion and stands on
// its own. It matches the app's scoring window.
const DupWindow = 48 * time.Hour

// MaxScoreAttempts is how often scoring is retried before an item is given up.
const MaxScoreAttempts = 3

// MaxScoreRetries is how often scoring may fail transiently (usage limit,
// CLI crash) before an item is given up: about 6 hours of 15-minute polls.
const MaxScoreRetries = 24

// MaxPingChecks is how often the check before a ping may fail (other than
// by the plan's usage limit) before the item is left to the digest.
const MaxPingChecks = 3

// Store wraps the SQLite database.
type Store struct{ db *sql.DB }

// Open opens (and if needed creates) the database at path with a background
// context. Production callers pass their run deadline with OpenContext.
func Open(path string) (*Store, error) {
	return OpenContext(context.Background(), path)
}

// OpenContext opens (and if needed creates) the database at path. Several
// units may use it at the same time (the feedback unit runs every minute),
// so transactions take the write lock when they begin (_txlock=immediate)
// and wait up to busy_timeout for it: a transaction that read first and then
// wrote would fail at once (SQLITE_BUSY) if another one wrote in between.
func OpenContext(ctx context.Context, path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	db.SetMaxOpenConns(1)
	unlock, err := lockDB(ctx, path+".migrate.lock")
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("lock db: %w", err)
	}
	defer unlock()
	var tables int // 0: a new database, which needs no snapshot
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master`).Scan(&tables); err != nil {
		db.Close()
		return nil, fmt.Errorf("read db: %w", err)
	}
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	need, err := needsMigration(ctx, db)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("check migrations: %w", err)
	}
	if need {
		if err := checkIntegrity(ctx, db, `PRAGMA integrity_check`); err != nil {
			db.Close()
			return nil, err
		}
		if tables > 0 {
			if err := snapshotBeforeMigrate(ctx, db, path); err != nil {
				db.Close()
				return nil, err
			}
		}
		if err := migrate(ctx, db); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	return &Store{db: db}, nil
}

// lockDB takes an exclusive advisory lock on path, retrying until it is free
// or ctx is done. It serializes schema setup, migration checks, snapshots and
// migrations across concurrent Opens in one or several processes.
func lockDB(ctx context.Context, path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// QuickCheck runs SQLite's PRAGMA quick_check, a faster IntegrityCheck. It
// reads the whole database, so it is not part of every open.
func (s *Store) QuickCheck(ctx context.Context) error {
	return checkIntegrity(ctx, s.db, `PRAGMA quick_check`)
}

// IntegrityCheck runs SQLite's full PRAGMA integrity_check.
func (s *Store) IntegrityCheck(ctx context.Context) error {
	return checkIntegrity(ctx, s.db, `PRAGMA integrity_check`)
}

func checkIntegrity(ctx context.Context, db *sql.DB, pragma string) error {
	rows, err := db.QueryContext(ctx, pragma)
	if err != nil {
		return fmt.Errorf("integrity check: %w", err)
	}
	defer rows.Close()
	var msgs []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return fmt.Errorf("integrity check: %w", err)
		}
		msgs = append(msgs, s)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("integrity check: %w", err)
	}
	if len(msgs) == 1 && msgs[0] == "ok" {
		return nil
	}
	return fmt.Errorf("database integrity check failed: %s", strings.Join(msgs[:min(len(msgs), 5)], "; "))
}

var migrationColumns = []struct{ table, name, def string }{
	{"items", "priority", "TEXT NOT NULL DEFAULT ''"},
	{"items", "mention", "INTEGER NOT NULL DEFAULT 0"},
	{"items", "hourly_sent_at", "INTEGER"},
	{"items", "score_retries", "INTEGER NOT NULL DEFAULT 0"},
	{"items", "urgent_rejected", "INTEGER NOT NULL DEFAULT 0"},
	{"items", "ping_checks", "INTEGER NOT NULL DEFAULT 0"},
	{"items", "original_published_at", "INTEGER NOT NULL DEFAULT 0"},
	{"items", "points", "INTEGER"},
	{"items", "comments", "INTEGER"},
	{"items", "reposts", "INTEGER"},
	{"items", "scored_points", "INTEGER"},
	{"items", "rescored", "INTEGER NOT NULL DEFAULT 0"},
	{"items", "canon_url", "TEXT NOT NULL DEFAULT ''"},
	{"items", "dup_of", "INTEGER"},
	{"items", "steering", "INTEGER NOT NULL DEFAULT 0"},
	{"items", "digest_repeat", "INTEGER NOT NULL DEFAULT 0"},
	{"items", "hourly_repeat", "INTEGER NOT NULL DEFAULT 0"},
	{"items", "near_miss_at", "INTEGER"},
	{"items", "score_reason", "TEXT NOT NULL DEFAULT ''"},
	{"sent_messages", "parts", "INTEGER"},
	{"sent_messages", "digest_id", "INTEGER"},
	{"sent_lines", "digest_id", "INTEGER"},
	{"feedback", "source", "TEXT"},
	{"feedback", "url", "TEXT"},
	{"feedback", "author", "TEXT"},
	{"feedback", "text", "TEXT"},
	{"feedback", "published_at", "INTEGER"},
	{"feedback", "fetched_at", "INTEGER"},
	{"feedback", "priority", "TEXT"},
	{"feedback", "mention", "INTEGER"},
	{"feedback", "score", "INTEGER"},
	{"feedback", "duplicate", "INTEGER"},
	{"feedback", "steering", "INTEGER"},
	{"feedback", "near_miss_at", "INTEGER"},
}

var migrationIndexes = []string{
	"items_canon ON items (canon_url)",
	"items_dup ON items (dup_of)",
	"sent_lines_digest ON sent_lines (digest_id, line)",
}

// needsMigration reports whether migrate will add a column or index or
// convert old "ping" rows. It runs before the write transaction so a
// snapshot can be taken outside it.
func needsMigration(ctx context.Context, db *sql.DB) (bool, error) {
	for _, c := range migrationColumns {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c.table, c.name).Scan(&n); err != nil {
			return false, err
		}
		if n == 0 {
			return true, nil
		}
	}
	for _, ix := range migrationIndexes {
		name, _, _ := strings.Cut(ix, " ")
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, name).Scan(&n); err != nil {
			return false, err
		}
		if n == 0 {
			return true, nil
		}
	}
	var old bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM items WHERE priority = 'ping')`).Scan(&old); err != nil {
		return false, err
	}
	return old, nil
}

// snapshotBeforeMigrate saves a copy next to the database before migrate
// changes its schema, so an interrupted or bad upgrade can be rolled back.
func snapshotBeforeMigrate(ctx context.Context, db *sql.DB, path string) error {
	prefix := filepath.Join(filepath.Dir(path), filepath.Base(path)+".pre-migrate-"+time.Now().UTC().Format("20060102T150405.000000000Z")+"-")
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(prefix)+"*")
	if err != nil {
		return fmt.Errorf("pre-migration snapshot: %w", err)
	}
	dst := f.Name()
	if err := f.Close(); err != nil {
		os.Remove(dst)
		return fmt.Errorf("pre-migration snapshot: %w", err)
	}
	if err := os.Remove(dst); err != nil {
		return fmt.Errorf("pre-migration snapshot: %w", err)
	}
	if err := vacuumInto(ctx, db, dst); err != nil {
		return fmt.Errorf("pre-migration snapshot: %w", err)
	}
	slog.Info("pre-migration snapshot written", "path", dst)
	return nil
}

// Backup writes a consistent online copy of the database to dst, which must
// not exist yet. Other units may keep using the database while it runs.
func (s *Store) Backup(ctx context.Context, dst string) error {
	if err := s.IntegrityCheck(ctx); err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	return vacuumInto(ctx, s.db, dst)
}

// vacuumInto writes dst with VACUUM INTO, chmods it to 0600 (SQLite uses the
// process umask) and removes a partial file if the export fails.
func vacuumInto(ctx context.Context, db *sql.DB, dst string) error {
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("%s already exists", dst)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := db.ExecContext(ctx, `VACUUM INTO '`+strings.ReplaceAll(dst, "'", "''")+`'`); err != nil {
		os.Remove(dst)
		return err
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		os.Remove(dst)
		return fmt.Errorf("chmod backup: %w", err)
	}
	return nil
}

// BackupDir returns the default backup directory for a database path.
func BackupDir(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), "backups")
}

// migrate adds columns that databases created by older versions lack.
// Messages recorded before sent_messages had parts keep it NULL (unknown);
// messages and lines recorded before they had a digest_id keep it NULL
// (lines numbered per message).
// The check and the ALTERs run in one write transaction (BEGIN IMMEDIATE),
// so units that start at the same time upgrade the database only once.
// A new canon_url column is filled in for the stored items; they are not
// linked as duplicates, only items stored later are.
func migrate(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	for _, c := range migrationColumns {
		var n int
		err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c.table, c.name).Scan(&n)
		if err == nil && n == 0 {
			_, err = conn.ExecContext(ctx, `ALTER TABLE `+c.table+` ADD COLUMN `+c.name+` `+c.def)
			if err == nil && c.name == "canon_url" {
				err = backfillCanon(ctx, conn)
			}
		}
		if err != nil {
			conn.ExecContext(ctx, `ROLLBACK`)
			return err
		}
	}
	for _, ix := range migrationIndexes {
		if _, err := conn.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS `+ix); err != nil {
			conn.ExecContext(ctx, `ROLLBACK`)
			return err
		}
	}
	// Votes of older versions: keep their item too, if it is still there.
	if _, err := conn.ExecContext(ctx, `UPDATE feedback SET (`+voteItem+`) = (SELECT `+voteItem+` FROM items WHERE id = item_id)
		WHERE fetched_at IS NULL AND item_id IN (SELECT id FROM items)`); err != nil {
		conn.ExecContext(ctx, `ROLLBACK`)
		return err
	}
	// Older databases used priority "ping" for mentions. Mentions are a
	// separate flag now, so they no longer outrank digest items.
	if _, err := conn.ExecContext(ctx, `UPDATE items SET mention = 1, priority = '' WHERE priority = 'ping'`); err != nil {
		conn.ExecContext(ctx, `ROLLBACK`)
		return err
	}
	_, err = conn.ExecContext(ctx, `COMMIT`)
	return err
}

// backfillCanon fills in canon_url for the stored items.
func backfillCanon(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT id, url FROM items`)
	if err != nil {
		return err
	}
	canon := map[int64]string{}
	for rows.Next() {
		var id int64
		var u string
		if err := rows.Scan(&id, &u); err != nil {
			rows.Close()
			return err
		}
		if c := CanonicalURL(u); c != "" {
			canon[id] = c
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for id, c := range canon {
		if _, err := conn.ExecContext(ctx, `UPDATE items SET canon_url = ? WHERE id = ?`, c, id); err != nil {
			return err
		}
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

var filteredSQL = fmt.Sprint(ScoreFiltered)

// Insert stores items that are not known yet and returns how many were new.
// A known item gets the higher of its old and new priority, so a post seen
// in the home timeline first still counts once it shows up as a mention.
// A known item with Metrics gets the higher of its old and new engagement
// numbers, and the new Text (which carries them for the model) if they rose;
// its first fetch time stays.
//
// A new item whose link (see CanonicalURL) was stored from another source in
// the last DupWindow is the same story: it is linked to the first item as a duplicate
// (dup_of), so only that one is scored, pinged and put into digests; the
// first item gets its discussion link if it had none. Items of one source
// are never merged (they differ by ext_id). Mentions and digest items are
// never linked, so they keep their own path; a linked item that later turns
// out to be one is unlinked.
func (s *Store) Insert(ctx context.Context, items []Item, now time.Time) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO items
		(source, ext_id, title, url, discuss_url, author, text, published_at, original_published_at, fetched_at, priority, mention,
		points, comments, reposts, canon_url)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	// An item that gains a priority or becomes a mention is exempt from
	// filter.drop: a filtered score is reset, so the model scores it.
	upd, err := tx.PrepareContext(ctx, `UPDATE items SET priority = ?, score = NULLIF(score, `+filteredSQL+`), dup_of = NULL
		WHERE source = ? AND ext_id = ? AND `+fmt.Sprintf(rank, "priority")+` < `+fmt.Sprintf(rank, "?"))
	if err != nil {
		return 0, err
	}
	defer upd.Close()
	markMention, err := tx.PrepareContext(ctx, `UPDATE items SET mention = 1, score = NULLIF(score, `+filteredSQL+`), dup_of = NULL
		WHERE source = ? AND ext_id = ? AND mention = 0`)
	if err != nil {
		return 0, err
	}
	defer markMention.Close()
	// Numbers never go down: X sources mostly see a known post again through
	// someone's repost, whose own numbers are lower. Text (which shows the
	// numbers) changes only when none fell and some rose, so it matches the
	// stored ones. SET expressions see the row's old values.
	refresh, err := tx.PrepareContext(ctx, `UPDATE items SET
		text = CASE WHEN ?1 >= COALESCE(points, 0) AND ?2 >= COALESCE(comments, 0) AND ?3 >= COALESCE(reposts, 0)
			AND (?1 > COALESCE(points, 0) OR ?2 > COALESCE(comments, 0) OR ?3 > COALESCE(reposts, 0)) THEN ?4 ELSE text END,
		points = MAX(COALESCE(points, 0), ?1), comments = MAX(COALESCE(comments, 0), ?2), reposts = MAX(COALESCE(reposts, 0), ?3)
		WHERE source = ?5 AND ext_id = ?6`)
	if err != nil {
		return 0, err
	}
	defer refresh.Close()
	first, err := tx.PrepareContext(ctx, `SELECT id FROM items
		WHERE canon_url = ? AND source != ? AND dup_of IS NULL AND mention = 0 AND id < ? AND fetched_at > ?
		ORDER BY id LIMIT 1`)
	if err != nil {
		return 0, err
	}
	defer first.Close()
	link, err := tx.PrepareContext(ctx, `UPDATE items SET dup_of = ? WHERE id = ?`)
	if err != nil {
		return 0, err
	}
	defer link.Close()
	discuss, err := tx.PrepareContext(ctx, `UPDATE items SET discuss_url = ? WHERE id = ? AND discuss_url = ''`)
	if err != nil {
		return 0, err
	}
	defer discuss.Close()
	n, dups := 0, 0
	for _, it := range items {
		var points, comments, reposts any // NULL: the source reports no numbers
		if it.Metrics {
			points, comments, reposts = max(it.Points, 0), max(it.Comments, 0), max(it.Reposts, 0)
		}
		canon := CanonicalURL(it.URL)
		res, err := stmt.ExecContext(ctx, it.Source, it.ExtID, it.Title, it.URL, it.DiscussURL,
			it.Author, it.Text, unix(it.Published), unix(it.OriginalPublished), now.Unix(), it.Priority, bit(it.Mention),
			points, comments, reposts, canon)
		if err != nil {
			return 0, fmt.Errorf("insert %s/%s: %w", it.Source, it.ExtID, err)
		}
		c, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		n += int(c)
		if c == 1 && canon != "" && !it.Mention && it.Priority != PriorityDigest {
			id, err := res.LastInsertId()
			if err != nil {
				return 0, err
			}
			var p int64
			switch err := first.QueryRowContext(ctx, canon, it.Source, id, now.Add(-DupWindow).Unix()).Scan(&p); {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return 0, fmt.Errorf("find first of %s/%s: %w", it.Source, it.ExtID, err)
			default:
				if _, err := link.ExecContext(ctx, p, id); err != nil {
					return 0, fmt.Errorf("link duplicate %s/%s: %w", it.Source, it.ExtID, err)
				}
				if it.DiscussURL != "" {
					if _, err := discuss.ExecContext(ctx, it.DiscussURL, p); err != nil {
						return 0, fmt.Errorf("carry discussion %s/%s: %w", it.Source, it.ExtID, err)
					}
				}
				dups++
			}
		}
		if c == 0 && it.Priority != "" {
			if _, err := upd.ExecContext(ctx, it.Priority, it.Source, it.ExtID, it.Priority); err != nil {
				return 0, fmt.Errorf("update priority %s/%s: %w", it.Source, it.ExtID, err)
			}
		}
		if c == 0 && it.Mention {
			if _, err := markMention.ExecContext(ctx, it.Source, it.ExtID); err != nil {
				return 0, fmt.Errorf("mark mention %s/%s: %w", it.Source, it.ExtID, err)
			}
		}
		if c == 0 && it.Metrics {
			if _, err := refresh.ExecContext(ctx, points, comments, reposts, it.Text, it.Source, it.ExtID); err != nil {
				return 0, fmt.Errorf("refresh engagement %s/%s: %w", it.Source, it.ExtID, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if dups > 0 {
		slog.Info("same story from another source, merged", "items", dups)
	}
	return n, nil
}

// unscored is the SQL condition for items that still need a score; args:
// MaxScoreAttempts, MaxScoreRetries, fetched-after time.
// unscored selects items that still need a score. A duplicate (dup_of)
// waits while its first item is scored or may still be; see unscoredArgs.
const unscored = `score IS NULL AND score_attempts < ? AND score_retries < ? AND fetched_at > ?
	AND (dup_of IS NULL OR NOT EXISTS (SELECT 1 FROM items p WHERE p.id = items.dup_of
		AND (p.score IS NOT NULL OR (p.score_attempts < ? AND p.score_retries < ? AND p.fetched_at > ?))))`

// unscoredArgs returns the arguments of unscored.
func unscoredArgs(since time.Time) []any {
	return []any{MaxScoreAttempts, MaxScoreRetries, since.Unix(), MaxScoreAttempts, MaxScoreRetries, since.Unix()}
}

// ItemText returns the text of a stored item; ok is false if it is unknown.
func (s *Store) ItemText(ctx context.Context, source, extID string) (text string, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT text FROM items WHERE source = ? AND ext_id = ?`, source, extID).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return text, err == nil, err
}

// Unscored returns items fetched after since that still need a score.
// Duplicates (dup_of) are left out while their first item is scored or may
// still be: they stay unscored, so they never ping or reach a digest. If
// the first item was given up, aged out of the window or pruned, the
// duplicate is scored itself, so the story is not lost.
func (s *Store) Unscored(ctx context.Context, since time.Time, limit int) ([]Item, error) {
	return s.query(ctx, `WHERE `+unscored+` ORDER BY id LIMIT ?`, append(unscoredArgs(since), limit)...)
}

// ScoreBatch returns the next items to score, oldest first: unscored items
// of one group, X posts or all other sources, whichever has the oldest
// unscored item, so no group waits behind the other. Anyone can write an X
// post; scoring them apart from web news limits how far text in one item
// can sway the scores of others.
//
// Items whose batch failed come after all others, so they block nobody, and
// in smaller batches after each failure (see scoreLevel), so the good ones
// get away from the bad one. The last attempt is always made alone: only an
// item that failed by itself is given up.
func (s *Store) ScoreBatch(ctx context.Context, since time.Time, limit int) ([]Item, error) {
	args := unscoredArgs(since)
	var x bool
	var level int
	err := s.db.QueryRowContext(ctx, `SELECT source = 'x', `+scoreLevel+` FROM items WHERE `+unscored+`
		ORDER BY 2, id LIMIT 1`, args...).Scan(&x, &level)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.query(ctx, `WHERE `+unscored+` AND (source = 'x') = ? AND `+scoreLevel+` = ?
		ORDER BY id LIMIT ?`, append(args, x, level, max(1, limit>>level))...)
}

// scoreLevel is how often an item's scoring batch size was halved: once per
// transient failure, three times per counted attempt. With MaxScoreAttempts-1
// attempts it is 6 or more: a batch of one for any size below 128.
const scoreLevel = `(score_retries + 3 * score_attempts)`

// CountScoreRetry counts a transient scoring failure for every id.
func (s *Store) CountScoreRetry(ctx context.Context, ids []int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE items SET score_retries = score_retries + 1 WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SaveScores stores scores and counts a failed attempt for every id in
// attempted that did not get a score. It notes the points each score saw,
// for RescoreRising.
func (s *Store) SaveScores(ctx context.Context, attempted []int64, scores []Score) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range attempted {
		if _, err := tx.ExecContext(ctx, `UPDATE items SET score_attempts = score_attempts + 1 WHERE id = ?`, id); err != nil {
			return err
		}
	}
	for _, sc := range scores {
		if _, err := tx.ExecContext(ctx, `UPDATE items SET score = ?, summary = ?, score_reason = ?, duplicate = ?, steering = ?, scored_points = points WHERE id = ?`,
			sc.Score, sc.Summary, sc.Reason, sc.Duplicate, sc.Steering, sc.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// KeepAccountsInDigest gives X mentions written by one of accounts the digest
// priority their account feed gives them. Databases from before the mention
// flag stored such posts as plain mentions.
func (s *Store) KeepAccountsInDigest(ctx context.Context, accounts []string) error {
	if len(accounts) == 0 {
		return nil
	}
	args := make([]any, len(accounts))
	for i, a := range accounts {
		args[i] = strings.ToLower(a)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE items SET priority = 'digest'
		WHERE source = 'x' AND mention = 1 AND priority = '' AND lower(author) IN (`+
		placeholders(len(accounts))+`)`, args...)
	return err
}

// Rising sets when an item that scored below the digest threshold is
// scored once more because its engagement grew after it was scored: HN
// points or X likes (Points) of at least HNPoints or XLikes (0: off).
type Rising struct {
	MinScore int // thresholds.digest
	HNPoints int
	XLikes   int
}

// RescoreRising queues items fetched after since that were scored (score
// >= 0) below r.MinScore with fewer points than r asks for, and have reached them since,
// for one more score (the model then sees the new numbers in Text). Each
// item is re-scored at most once, and never pings afterwards (see
// PingRules.where): by then the story may be hours old. Items scored before
// their points were stored and shown near misses are left alone. It returns how many items were
// queued.
func (s *Store) RescoreRising(ctx context.Context, r Rising, since time.Time) (int64, error) {
	var conds []string
	var args []any
	if r.HNPoints > 0 {
		conds, args = append(conds, `(source = 'hn' AND scored_points < ? AND points >= ?)`), append(args, r.HNPoints, r.HNPoints)
	}
	if r.XLikes > 0 {
		conds, args = append(conds, `(source = 'x' AND scored_points < ? AND points >= ?)`), append(args, r.XLikes, r.XLikes)
	}
	if len(conds) == 0 {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE items SET score = NULL, score_attempts = 0, score_retries = 0, rescored = 1
		WHERE rescored = 0 AND score >= 0 AND score < ? AND priority = '' AND fetched_at > ?
			AND urgent_sent_at IS NULL AND digest_sent_at IS NULL AND hourly_sent_at IS NULL AND near_miss_at IS NULL
			AND (`+strings.Join(conds, " OR ")+`)`, append([]any{r.MinScore, since.Unix()}, args...)...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PingRules decide which items may ping.
type PingRules struct {
	MinScore int // thresholds.urgent
	// Follows are X usernames (any case) whose mentions may ping. Mentions
	// from authors seen in the home timeline or an account feed, and
	// mentions that are also posts of an account feed, may ping too. Other
	// mentions reach the digest at most: anyone can write a mention, so its
	// score alone must not interrupt the reader.
	Follows []string
	// NeverPing are sources (item Source values) whose items reach the
	// digest but never ping. A merged story may ping if any of its items
	// (the first one or a duplicate) comes from another source.
	NeverPing []string
	// NotBefore: items published before it never ping (old news). Reposts
	// count from when the original was published, undated items from when
	// they were fetched. Zero: no age limit.
	NotBefore time.Time
}

// where returns the SQL condition for items that may ping. Re-scored items
// (see RescoreRising) and items flagged as steering never ping.
func (r PingRules) where() (string, []any) {
	cond := `score >= ? AND duplicate = 0 AND steering = 0 AND ping_checks < ? AND rescored = 0`
	args := []any{r.MinScore, MaxPingChecks}
	if len(r.NeverPing) > 0 {
		in := placeholders(len(r.NeverPing))
		cond += ` AND (source NOT IN (` + in + `) OR EXISTS (SELECT 1 FROM items d
			WHERE d.dup_of = items.id AND d.source NOT IN (` + in + `)))`
		for range 2 {
			for _, src := range r.NeverPing {
				args = append(args, src)
			}
		}
	}
	if !r.NotBefore.IsZero() {
		cond += ` AND COALESCE(NULLIF(original_published_at, 0), NULLIF(published_at, 0), fetched_at) >= ?`
		args = append(args, r.NotBefore.Unix())
	}
	cond += ` AND (mention = 0 OR priority = 'digest'
		OR (author != '' AND EXISTS (SELECT 1 FROM items f WHERE f.source = 'x' AND f.mention = 0
			AND f.author != '' AND lower(f.author) = lower(items.author)))`
	if len(r.Follows) > 0 {
		cond += ` OR lower(author) IN (` + placeholders(len(r.Follows)) + `)`
		for _, f := range r.Follows {
			args = append(args, strings.ToLower(f))
		}
	}
	return cond + `)`, args
}

// PendingUrgent returns the items that may ping and were not sent yet,
// mentions first.
func (s *Store) PendingUrgent(ctx context.Context, r PingRules, since time.Time, limit int) ([]Item, error) {
	cond, args := r.where()
	return s.query(ctx, `WHERE `+cond+` AND urgent_sent_at IS NULL AND fetched_at > ?
		ORDER BY mention DESC, score DESC, id LIMIT ?`, append(args, since.Unix(), limit)...)
}

// UrgentTitles returns titles of items pinged after sentSince and of items
// PendingUrgent would still send after pendingSince, so the model can flag
// repeats of the same story even before the first one went out.
func (s *Store) UrgentTitles(ctx context.Context, r PingRules, sentSince, pendingSince time.Time) ([]string, error) {
	cond, args := r.where()
	rows, err := s.db.QueryContext(ctx, `SELECT title FROM items
		WHERE (urgent_sent_at > ? AND urgent_rejected = 0) OR (urgent_sent_at IS NULL AND fetched_at > ? AND `+cond+`)
		ORDER BY urgent_sent_at IS NULL, urgent_sent_at, id`, append([]any{sentSince.Unix(), pendingSince.Unix()}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// MarkUrgentSent records that an urgent ping went out.
func (s *Store) MarkUrgentSent(ctx context.Context, id int64, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE items SET urgent_sent_at = ? WHERE id = ?`, now.Unix(), id)
	return err
}

// MarkUrgentRejected records that a ping was refused for good, by Telegram or
// by the check before pinging: it is not sent again, and since the reader
// never saw it, UrgentTitles leaves it out. It can still reach the digest.
func (s *Store) MarkUrgentRejected(ctx context.Context, id int64, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE items SET urgent_sent_at = ?, urgent_rejected = 1 WHERE id = ?`, now.Unix(), id)
	return err
}

// CountPingCheck counts a failed check before a ping and returns the new count.
func (s *Store) CountPingCheck(ctx context.Context, id int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `UPDATE items SET ping_checks = ping_checks + 1 WHERE id = ? RETURNING ping_checks`, id).Scan(&n)
	return n, err
}

// DigestKind selects the daily or the hourly digest.
type DigestKind int

const (
	// Daily digests (08:00, 18:00). By default they carry only items no
	// digest of either kind has shown yet; in recap mode they carry
	// everything since the last daily, including items hourly updates showed.
	Daily DigestKind = iota
	// Hourly updates carry only items no digest of either kind has shown.
	Hourly
)

// alwaysDigest returns the SQL condition for priority "digest" items that may
// go into a digest: all, or with alwaysMin above 0 those that scored at least
// alwaysMin, those scoring gave up on (their worth is unknown) and mentions
// of the reader. Items still to be scored wait.
func alwaysDigest(alwaysMin int) (string, []any) {
	if alwaysMin <= 0 {
		return `priority = 'digest'`, nil
	}
	return `(priority = 'digest' AND (mention = 1 OR score >= ?
		OR (score IS NULL AND (score_attempts >= ? OR score_retries >= ?))))`, []any{alwaysMin, MaxScoreAttempts, MaxScoreRetries}
}

// PendingDigest returns the items for the next digest (daily or hourly):
// at most maxDigest digest items (priority "digest", see alwaysDigest), then the
// best-scored items scoring at least minScore, up to limit in total. Capping
// digest items keeps a few busy accounts from crowding out all other news;
// the ones over the cap stay pending for the next digest.
// With recap set (a daily digest in recap mode), items hourly updates already
// showed are included again. Shown near misses (see NearMisses) are not.
func (s *Store) PendingDigest(ctx context.Context, recap bool, minScore, alwaysMin int, since time.Time, limit, maxDigest int) ([]Item, error) {
	notSent := "digest_sent_at IS NULL AND hourly_sent_at IS NULL"
	if recap {
		notSent = "digest_sent_at IS NULL"
	}
	always, args := alwaysDigest(alwaysMin)
	digest, err := s.query(ctx, `WHERE `+always+` AND `+notSent+` AND fetched_at > ?
		ORDER BY score DESC, id LIMIT ?`, append(args, since.Unix(), min(maxDigest, limit))...)
	if err != nil {
		return nil, err
	}
	rest, err := s.query(ctx, `WHERE priority != 'digest' AND score >= ? AND near_miss_at IS NULL AND `+notSent+` AND fetched_at > ?
		ORDER BY score DESC, id LIMIT ?`, minScore, since.Unix(), limit-len(digest))
	if err != nil {
		return nil, err
	}
	return append(digest, rest...), nil
}

// NearMisses returns up to limit random items fetched after since that scored
// one or two points below minScore and were never shown, for the reader to
// vote on. Random, not the best: the votes are to be a fair sample. Mentions,
// duplicates and items flagged as steering are left out.
func (s *Store) NearMisses(ctx context.Context, minScore int, since time.Time, limit int) ([]Item, error) {
	return s.query(ctx, `WHERE score BETWEEN ? AND ? AND fetched_at > ? AND priority != 'digest'
		AND mention = 0 AND duplicate = 0 AND steering = 0 AND dup_of IS NULL
		AND urgent_sent_at IS NULL AND digest_sent_at IS NULL AND hourly_sent_at IS NULL AND near_miss_at IS NULL
		ORDER BY RANDOM() LIMIT ?`, max(0, minScore-2), minScore-1, since.Unix(), limit)
}

// MarkNearMisses records that a digest showed these items as near misses.
// They don't count as digest items: not for DigestSources, and not for
// RecentDigestTitles.
func (s *Store) MarkNearMisses(ctx context.Context, ids []int64, now time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{now.Unix()}
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE items SET near_miss_at = ? WHERE id IN (`+placeholders(len(ids))+`)`, args...)
	return err
}

// RecentDigestTitles returns the titles of items that went out in any digest
// (daily or hourly) after since, newest first, at most limit; with recap set
// (a daily digest in recap mode) only earlier daily digests count, since it
// repeats the hourly ones on purpose. The digest model uses them to skip
// repeated stories.
func (s *Store) RecentDigestTitles(ctx context.Context, recap bool, since time.Time, limit int) ([]string, error) {
	cond, sent := "digest_sent_at > ? OR hourly_sent_at > ?", "MAX(COALESCE(digest_sent_at, 0), COALESCE(hourly_sent_at, 0))"
	args := []any{since.Unix(), since.Unix()}
	if recap {
		cond, sent, args = "digest_sent_at > ?", "digest_sent_at", args[:1]
	}
	rows, err := s.db.QueryContext(ctx, `SELECT title FROM items WHERE `+cond+` ORDER BY `+sent+` DESC, id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DigestSources returns how many items digests showed after since, per
// source, counting the digests RecentDigestTitles counts: both kinds, or
// with recap set only daily digests. Items left out as repeats don't count.
func (s *Store) DigestSources(ctx context.Context, recap bool, since time.Time) (map[string]int, error) {
	daily, hourly := "(digest_sent_at > ? AND digest_repeat = 0)", "(hourly_sent_at > ? AND hourly_repeat = 0)"
	cond, args := daily+" OR "+hourly, []any{since.Unix(), since.Unix()}
	if recap {
		cond, args = daily, args[:1]
	}
	rows, err := s.db.QueryContext(ctx, `SELECT source, COUNT(*) FROM items WHERE `+cond+` GROUP BY source`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var src string
		var n int
		if err := rows.Scan(&src, &n); err != nil {
			return nil, err
		}
		out[src] = n
	}
	return out, rows.Err()
}

// Counts is the current backlog shown by newsagent status.
type Counts struct {
	Items          int
	Unscored       int
	PendingPings   int
	PendingDigests int
}

// Counts returns the backlog counts: all stored items, unscored items still
// in the 48-hour scoring window, pending urgent pings in the 24-hour ping
// window, and items waiting for a digest in the 36-hour digest window (see
// PendingDigest).
func (s *Store) Counts(ctx context.Context, r PingRules, digestMin, alwaysMin int, now time.Time) (Counts, error) {
	var c Counts
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&c.Items); err != nil {
		return c, err
	}
	args := unscoredArgs(now.Add(-48 * time.Hour))
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items WHERE `+unscored, args...).Scan(&c.Unscored); err != nil {
		return c, err
	}
	cond, pargs := r.where()
	pargs = append(pargs, now.Add(-24*time.Hour).Unix())
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items WHERE `+cond+` AND urgent_sent_at IS NULL AND fetched_at > ?`, pargs...).Scan(&c.PendingPings); err != nil {
		return c, err
	}
	always, dargs := alwaysDigest(alwaysMin)
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items
		WHERE (`+always+` OR (priority != 'digest' AND score >= ?))
		AND digest_sent_at IS NULL AND hourly_sent_at IS NULL AND fetched_at > ?`,
		append(dargs, digestMin, now.Add(-36*time.Hour).Unix())...).Scan(&c.PendingDigests); err != nil {
		return c, err
	}
	return c, nil
}

// Origin is where items come from: a source or, for X posts, their author (in
// lower case).
type Origin struct{ Source, Author string }

// Arrivals returns, for each origin, when it brought new items after since:
// the distinct fetch times, oldest first.
func (s *Store) Arrivals(ctx context.Context, since time.Time) (map[Origin][]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT source, CASE source WHEN 'x' THEN lower(author) ELSE '' END, fetched_at
		FROM items WHERE fetched_at > ? ORDER BY fetched_at`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[Origin][]time.Time{}
	for rows.Next() {
		var o Origin
		var at int64
		if err := rows.Scan(&o.Source, &o.Author, &at); err != nil {
			return nil, err
		}
		out[o] = append(out[o], time.Unix(at, 0))
	}
	return out, rows.Err()
}

// SourceStat is what one source brought. An item has a score (Low to
// Urgent), was filtered, or has none: Merged, GivenUp or Waiting.
type SourceStat struct {
	Source string
	Items  int
	// Low scored 3 or more below the digest threshold, Near 1 or 2 below,
	// Digest reached it, and Urgent reached the ping threshold.
	Low, Near, Digest, Urgent int
	Filtered                  int // by filter.drop
	Merged                    int // the same story as an item of another source
	GivenUp                   int // scoring failed too often, or the item got too old
	Waiting                   int
	Shown                     int // in at least one digest
	Pings                     int
	Liked, Disliked           int
	Newest                    time.Time // by publish time; undated items: fetch time
}

// newestItem is when the newest item of a group was published (undated:
// fetched).
const newestItem = `MAX(COALESCE(NULLIF(published_at, 0), fetched_at))`

// SourceStats returns the stats of each source with items fetched after
// since. waitSince is the start of the scoring window (see Unscored).
func (s *Store) SourceStats(ctx context.Context, digestMin, urgentMin int, since, waitSince time.Time) ([]SourceStat, error) {
	args := []any{digestMin - 2, digestMin - 2, digestMin, digestMin, urgentMin, urgentMin}
	args = append(args, unscoredArgs(waitSince)...) // merged
	args = append(args, unscoredArgs(waitSince)...) // waiting
	rows, err := s.db.QueryContext(ctx, `SELECT source, COUNT(*),
		COUNT(*) FILTER (WHERE score >= 0 AND score < ?),
		COUNT(*) FILTER (WHERE score >= 0 AND score >= ? AND score < ?),
		COUNT(*) FILTER (WHERE score >= ? AND score < ?),
		COUNT(*) FILTER (WHERE score >= ?),
		COUNT(*) FILTER (WHERE score = `+filteredSQL+`),
		COUNT(*) FILTER (WHERE score IS NULL AND dup_of IS NOT NULL AND NOT (`+unscored+`)),
		COUNT(*) FILTER (WHERE `+unscored+`),
		COUNT(*) FILTER (WHERE score IS NULL),
		COUNT(*) FILTER (WHERE (digest_sent_at IS NOT NULL AND digest_repeat = 0) OR (hourly_sent_at IS NOT NULL AND hourly_repeat = 0)),
		COUNT(*) FILTER (WHERE urgent_sent_at IS NOT NULL AND urgent_rejected = 0),
		COUNT(*) FILTER (WHERE EXISTS (SELECT 1 FROM feedback f WHERE f.item_id = items.id AND f.vote = 1)),
		COUNT(*) FILTER (WHERE EXISTS (SELECT 1 FROM feedback f WHERE f.item_id = items.id AND f.vote = -1)),
		`+newestItem+` FROM items WHERE fetched_at > ? GROUP BY source`, append(args, since.Unix())...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SourceStat
	for rows.Next() {
		var st SourceStat
		var unscoredItems int
		var newest int64
		if err := rows.Scan(&st.Source, &st.Items, &st.Low, &st.Near, &st.Digest, &st.Urgent, &st.Filtered, &st.Merged, &st.Waiting,
			&unscoredItems, &st.Shown, &st.Pings, &st.Liked, &st.Disliked, &newest); err != nil {
			return nil, err
		}
		st.GivenUp = unscoredItems - st.Merged - st.Waiting
		st.Newest = time.Unix(newest, 0)
		out = append(out, st)
	}
	return out, rows.Err()
}

// AccountStat is what one X account brought.
type AccountStat struct {
	Posts  int
	Newest time.Time
}

// XPosts returns the stats of each author (in lower case) of X posts fetched
// after since.
func (s *Store) XPosts(ctx context.Context, since time.Time) (map[string]AccountStat, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT lower(author), COUNT(*), `+newestItem+` FROM items
		WHERE source = 'x' AND fetched_at > ? GROUP BY 1`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]AccountStat{}
	for rows.Next() {
		var author string
		var st AccountStat
		var newest int64
		if err := rows.Scan(&author, &st.Posts, &newest); err != nil {
			return nil, err
		}
		st.Newest = time.Unix(newest, 0)
		out[author] = st
	}
	return out, rows.Err()
}

// Run is the record of one poll or digest. It holds numbers only: no item
// text and no error text.
type Run struct {
	Kind     string // "poll", "digest" (daily) or "hourly"
	Start    time.Time
	Duration time.Duration
	Result   string // RunOK, RunBusy or RunFailed
	New      int    // items stored for the first time
	Scored   int
	Waiting  int // unscored items left at the end; set by SaveRun
	Held     int // world items the digest's BRICS quota held back
	// Claude calls that returned a result, and what the CLI reported for them.
	Calls, InputTokens, OutputTokens int
	CostUSD                          float64
}

// Results of a Run.
const (
	RunOK     = "ok"
	RunBusy   = "busy" // the model was not available for a while
	RunFailed = "failed"
)

// RunRetention is how long run records are kept.
const RunRetention = 90 * 24 * time.Hour

// SaveRun stores r with the number of items still waiting for a score, and
// deletes records older than RunRetention. waitSince is the start of the
// scoring window (see Unscored).
func (s *Store) SaveRun(ctx context.Context, r Run, waitSince time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	args := append([]any{r.Kind, r.Start.Unix(), r.Duration.Milliseconds(), r.Result, r.New, r.Scored, r.Held,
		r.Calls, r.InputTokens, r.OutputTokens, r.CostUSD}, unscoredArgs(waitSince)...)
	if _, err := tx.ExecContext(ctx, `INSERT INTO runs (kind, started_at, duration_ms, result, new_items, scored, held,
		calls, input_tokens, output_tokens, cost_usd, waiting)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, (SELECT COUNT(*) FROM items WHERE `+unscored+`))`, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM runs WHERE started_at < ?`, r.Start.Add(-RunRetention).Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// Runs returns the records of runs started after since, oldest first.
func (s *Store) Runs(ctx context.Context, since time.Time) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind, started_at, duration_ms, result, new_items, scored, waiting, held,
		calls, input_tokens, output_tokens, cost_usd FROM runs WHERE started_at > ? ORDER BY started_at, id`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		var start, ms int64
		if err := rows.Scan(&r.Kind, &start, &ms, &r.Result, &r.New, &r.Scored, &r.Waiting, &r.Held,
			&r.Calls, &r.InputTokens, &r.OutputTokens, &r.CostUSD); err != nil {
			return nil, err
		}
		r.Start, r.Duration = time.Unix(start, 0), time.Duration(ms)*time.Millisecond
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkDigestSent records that items went out in a digest of the given kind.
func (s *Store) MarkDigestSent(ctx context.Context, kind DigestKind, ids []int64, now time.Time) error {
	return s.MarkDigest(ctx, kind, ids, nil, now)
}

// MarkDigest records, in one transaction, the items a digest of the given
// kind showed and the ones it left out as repeats of earlier digests. Both
// count as done for that kind; only shown items count for DigestSources.
// An item in both lists was shown.
func (s *Store) MarkDigest(ctx context.Context, kind DigestKind, shown, repeats []int64, now time.Time) error {
	col, rep := "digest_sent_at", "digest_repeat"
	if kind == Hourly {
		col, rep = "hourly_sent_at", "hourly_repeat"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Shown items last, so they win.
	for i, ids := range [][]int64{repeats, shown} {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE items SET `+col+` = ?, `+rep+` = ? WHERE id = ?`, now.Unix(), 1-i, id); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Retention is how long items are kept after they were fetched. It must be
// longer than the max_age filter, so a pruned item that is still in its feed
// is too old to be fetched again as new.
const Retention = 30 * 24 * time.Hour

// UndatedRetention applies to items without a publish date: max_age can't
// filter them, so only their row stops them from coming back as new.
const UndatedRetention = 365 * 24 * time.Hour

// FeedbackRetention is how long the reader's votes are kept.
const FeedbackRetention = 365 * 24 * time.Hour

// Prune deletes items older than Retention, or UndatedRetention for items
// without a publish date, the record of messages sent before Retention
// (votes on them are no longer taken) and votes older than
// FeedbackRetention. It returns how many items it deleted.
func (s *Store) Prune(ctx context.Context, now time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM items
		WHERE (published_at > 0 AND fetched_at < ?) OR fetched_at < ?`,
		now.Add(-Retention).Unix(), now.Add(-UndatedRetention).Unix())
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	for _, t := range []string{"sent_messages", "sent_lines"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+t+` WHERE sent_at < ?`, now.Add(-Retention).Unix()); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM feedback WHERE voted_at < ?`, now.Add(-FeedbackRetention).Unix()); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// Sent is a sent Telegram message that shows items, as RecordMessage
// records it.
type Sent struct {
	MessageID int64
	Items     []int64 // the items a vote on the whole message counts for
	// Lines are the items of each numbered line of the message: Lines[i] is
	// line LinesBefore+i+1.
	Lines       [][]int64
	LinesBefore int
	// Parts is 0 for a ping, else the number of messages of the digest the
	// message is a part of.
	Parts int
	// Digest is an id unique to the digest send the message is a part of
	// (0 for a ping). Its messages number their lines straight through, so
	// a line number refers to the whole digest. 0 with Parts > 0 records a
	// digest message as older versions did: lines numbered per message,
	// from 1.
	Digest int64
}

// RecordMessage remembers which items a sent Telegram message shows, and
// the items of each of its numbered lines, so the reader's vote on it, or
// on its lines, can be attributed.
func (s *Store) RecordMessage(ctx context.Context, m Sent, now time.Time) error {
	switch {
	case m.Parts < 0 || m.Digest < 0 || m.LinesBefore < 0:
		return fmt.Errorf("record message: bad parts %d, digest %d or lines before %d", m.Parts, m.Digest, m.LinesBefore)
	case m.Parts == 0 && m.Digest != 0:
		return errors.New("record message: digest id on a ping")
	case m.Digest == 0 && m.LinesBefore != 0:
		return errors.New("record message: lines numbered on from another message without a digest id")
	}
	var digest any // NULL without a digest id
	if m.Digest != 0 {
		digest = m.Digest
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range m.Items {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO sent_messages (message_id, item_id, sent_at, parts, digest_id) VALUES (?, ?, ?, ?, ?)`,
			m.MessageID, id, now.Unix(), m.Parts, digest); err != nil {
			return err
		}
	}
	for i, ids := range m.Lines {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO sent_lines (message_id, line, item_id, sent_at, digest_id) VALUES (?, ?, ?, ?, ?)`,
				m.MessageID, m.LinesBefore+i+1, id, now.Unix(), digest); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Vote is the reader's vote on a sent message: +1 (liked), -1 (disliked) or
// 0 (vote withdrawn). At is when the reader voted. Lines, if set, are the
// numbers of the lines voted on (+1 or -1 only): lines of the message's
// whole digest if it has a digest id, else of the message only; otherwise
// the vote is on the whole message. Latest, for a vote with Lines, means the
// message is not known (MessageID is ignored): the vote is on the latest
// digest sent at or before At.
type Vote struct {
	MessageID int64
	Value     int
	At        time.Time
	Lines     []int
	Latest    bool
}

// VoteResult is what ApplyVotes did with a vote.
type VoteResult int

const (
	// VoteUnknown: the message is not recorded, the vote was ignored.
	VoteUnknown VoteResult = iota
	// VoteApplied: the vote was stored.
	VoteApplied
	// VoteTooMany: the message shows too many items, the vote was ignored.
	VoteTooMany
	// VoteNoLine: none of the vote's line numbers is a line of the message,
	// the vote was ignored.
	VoteNoLine
	// VoteNoDigest: a Latest vote found no digest message sent at or before
	// it, within LatestDigestWindow, or the latest message it found was recorded before messages had
	// a kind (it may be a ping or a digest part); the vote was ignored.
	VoteNoDigest
	// VoteSplitDigest: a Latest vote's digest went out in several messages,
	// each numbered from 1 (recorded by an older version, without a digest
	// id), so its lines are ambiguous; the vote was ignored.
	VoteSplitDigest
)

// ApplyVotes applies votes in order to the items of their messages, in one
// transaction: a later vote on an item replaces an earlier one, but the copy of
// the item stored with the first one stays (see voteItem). Applying the
// same votes again gives the same result. Votes on messages that are not
// recorded (alarms, other programs' messages, pruned) are ignored, and so
// are votes on messages showing more than maxItems items: such a vote is
// likely about the whole digest, not each item in it. A vote with Lines
// counts for the items of those lines of the message's digest (of the
// message only if it has no digest id), whatever their number; line numbers
// the digest lacks are ignored. A Latest vote counts for the latest digest
// sent at or before its time within LatestDigestWindow, if it has a digest
// id or went out in one message. It returns what it did with each vote, in
// the order of votes, and how many line numbers it ignored; results only
// hold once the transaction committed, i.e. if err is nil.
func (s *Store) ApplyVotes(ctx context.Context, votes []Vote, maxItems int) ([]VoteResult, int, error) {
	if len(votes) == 0 {
		return nil, 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	res := make([]VoteResult, len(votes))
	ignored := 0
	for i, v := range votes {
		if v.Latest {
			if len(v.Lines) == 0 {
				return nil, 0, errors.New("apply votes: latest-digest vote without lines")
			}
			r, mid, err := latestDigest(ctx, tx, v.At)
			if err != nil {
				return nil, 0, err
			}
			if r != VoteApplied {
				res[i] = r
				continue
			}
			v.MessageID = mid
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sent_messages WHERE message_id = ?`, v.MessageID).Scan(&n); err != nil {
			return nil, 0, err
		}
		if n == 0 && len(v.Lines) > 0 {
			// A message with near misses only has lines, but no items.
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sent_lines WHERE message_id = ?`, v.MessageID).Scan(&n); err != nil {
				return nil, 0, err
			}
		}
		if n == 0 {
			continue
		}
		if len(v.Lines) > 0 {
			r, skipped, err := applyLines(ctx, tx, v)
			if err != nil {
				return nil, 0, err
			}
			res[i], ignored = r, ignored+skipped
			continue
		}
		if n > maxItems {
			res[i] = VoteTooMany
			continue
		}
		res[i] = VoteApplied
		switch v.Value {
		case 1, -1:
			_, err = tx.ExecContext(ctx, insertVote+` FROM sent_messages m JOIN items i ON i.id = m.item_id WHERE m.message_id = ?`+onRevote,
				v.Value, v.At.Unix(), v.MessageID)
		case 0:
			_, err = tx.ExecContext(ctx, `DELETE FROM feedback WHERE item_id IN
				(SELECT item_id FROM sent_messages WHERE message_id = ?)`, v.MessageID)
		default:
			err = fmt.Errorf("apply votes: bad vote %d", v.Value)
		}
		if err != nil {
			return nil, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return res, ignored, nil
}

// LatestDigestWindow is how long before a vote without a reply its digest
// may have been sent: an older digest is not the one the reader means.
const LatestDigestWindow = 24 * time.Hour

// latestDigest returns the id of the latest message sent at or before at,
// and at most LatestDigestWindow before it, that is not a ping
// (VoteApplied), if it has a digest id (its lines are numbered through the
// whole digest) or is a whole digest of one message.
// Recording a message is the last step of sending it, so a digest sent
// after at was recorded after at too, and never counts.
func latestDigest(ctx context.Context, tx *sql.Tx, at time.Time) (VoteResult, int64, error) {
	var mid int64
	var parts, digest sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT message_id, parts, digest_id FROM sent_messages
		WHERE sent_at <= ? AND sent_at >= ? AND (parts IS NULL OR parts > 0) ORDER BY sent_at DESC, message_id DESC LIMIT 1`,
		at.Unix(), at.Add(-LatestDigestWindow).Unix()).Scan(&mid, &parts, &digest)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return VoteNoDigest, 0, nil
	case err != nil:
		return 0, 0, err
	case digest.Valid:
		return VoteApplied, mid, nil
	case !parts.Valid:
		return VoteNoDigest, 0, nil
	case parts.Int64 > 1:
		return VoteSplitDigest, 0, nil
	}
	return VoteApplied, mid, nil
}

// applyLines applies a vote on lines of a recorded message to the items of
// those lines: lines of its whole digest if it has a digest id, else of the
// message only. It returns VoteNoLine if none of the lines exist, and how
// many of the line numbers are missing.
func applyLines(ctx context.Context, tx *sql.Tx, v Vote) (VoteResult, int, error) {
	if v.Value != 1 && v.Value != -1 {
		return 0, 0, fmt.Errorf("apply votes: bad line vote %d", v.Value)
	}
	var digest sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT digest_id FROM sent_messages WHERE message_id = ?1
		UNION ALL SELECT digest_id FROM sent_lines WHERE message_id = ?1 LIMIT 1`, v.MessageID).Scan(&digest); err != nil {
		return 0, 0, err
	}
	where, key := `l.message_id = ?`, v.MessageID
	if digest.Valid {
		where, key = `l.digest_id = ?`, digest.Int64
	}
	r, missing := VoteNoLine, 0
	for _, l := range v.Lines {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sent_lines l WHERE `+where+` AND l.line = ?`, key, l).Scan(&n); err != nil {
			return 0, 0, err
		}
		if n == 0 {
			missing++
			continue
		}
		r = VoteApplied
		if _, err := tx.ExecContext(ctx, insertVote+` FROM sent_lines l JOIN items i ON i.id = l.item_id WHERE `+where+` AND l.line = ?`+onRevote,
			v.Value, v.At.Unix(), key, l); err != nil {
			return 0, 0, err
		}
	}
	return r, missing, nil
}

// Feedback returns the titles of the items the reader liked and disliked,
// newest vote first, at most limit of each.
func (s *Store) Feedback(ctx context.Context, limit int) (liked, disliked []string, err error) {
	for _, v := range []struct {
		vote int
		out  *[]string
	}{{1, &liked}, {-1, &disliked}} {
		rows, err := s.db.QueryContext(ctx, `SELECT title FROM feedback WHERE vote = ? ORDER BY voted_at DESC, item_id DESC LIMIT ?`, v.vote, limit)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var t string
			if err := rows.Scan(&t); err != nil {
				rows.Close()
				return nil, nil, err
			}
			*v.out = append(*v.out, t)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, nil, err
		}
	}
	return liked, disliked, nil
}

// EvalItem is a stored item with its flags and feedback vote, for the
// offline eval harness.
type EvalItem struct {
	Item
	FetchedAt  time.Time
	Duplicate  bool
	Steering   bool
	UrgentSent bool
	DigestSent bool
	Vote       int  // 1 liked, -1 disliked, 0 none
	NearMiss   bool // shown as a near miss (see NearMisses), not as a digest item
}

// EvalItems returns up to limit scored items (newest first in the database,
// returned in id order), with their stored duplicate/steering flags, sent
// markers and feedback votes. Items filter.drop marked are left out.
func (s *Store) EvalItems(ctx context.Context, limit int) ([]EvalItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT i.id, i.source, i.ext_id, i.title, i.url, i.discuss_url, i.author, i.text,
		i.published_at, i.fetched_at, COALESCE(i.score, 0), i.summary, i.priority, i.mention, i.points IS NOT NULL,
		COALESCE(i.points, 0), COALESCE(i.comments, 0), COALESCE(i.reposts, 0),
		i.duplicate, i.steering, (i.urgent_sent_at IS NOT NULL AND i.urgent_rejected = 0),
		(i.digest_sent_at IS NOT NULL OR i.hourly_sent_at IS NOT NULL), i.near_miss_at IS NOT NULL, COALESCE(f.vote, 0)
		FROM items i LEFT JOIN feedback f ON f.item_id = i.id
		WHERE i.score >= 0 ORDER BY i.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EvalItem
	for rows.Next() {
		var ev EvalItem
		var pub, fetched int64
		var mention, dup, steering, urgent, digest, vote int
		if err := rows.Scan(&ev.ID, &ev.Source, &ev.ExtID, &ev.Title, &ev.URL, &ev.DiscussURL, &ev.Author, &ev.Text,
			&pub, &fetched, &ev.Score, &ev.Summary, &ev.Priority, &mention, &ev.Metrics,
			&ev.Points, &ev.Comments, &ev.Reposts, &dup, &steering, &urgent, &digest, &ev.NearMiss, &vote); err != nil {
			return nil, err
		}
		ev.Mention = mention != 0
		ev.Duplicate = dup != 0
		ev.Steering = steering != 0
		ev.UrgentSent = urgent != 0
		ev.DigestSent = digest != 0
		ev.Vote = vote
		if pub > 0 {
			ev.Published = time.Unix(pub, 0).UTC()
		}
		if fetched > 0 {
			ev.FetchedAt = time.Unix(fetched, 0).UTC()
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// Get returns the value for key, or "" if unset.
func (s *Store) Get(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// Set stores value under key.
func (s *Store) Set(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO kv (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// DeleteBefore deletes the keys that start with prefix and sort before
// bound, which must start with prefix too. With date-suffixed keys this
// drops all days before bound's.
func (s *Store) DeleteBefore(ctx context.Context, prefix, bound string) error {
	if prefix == "" || !strings.HasPrefix(bound, prefix) {
		return fmt.Errorf("delete before: bound %q lacks prefix %q", bound, prefix)
	}
	// Every key in [prefix, bound) starts with prefix.
	_, err := s.db.ExecContext(ctx, `DELETE FROM kv WHERE key >= ? AND key < ?`, prefix, bound)
	return err
}

func (s *Store) query(ctx context.Context, where string, args ...any) ([]Item, error) {
	q := `SELECT id, source, ext_id, title, url, discuss_url, author, text, published_at,
		COALESCE(score, 0), summary, priority, mention, points IS NOT NULL,
		COALESCE(points, 0), COALESCE(comments, 0), COALESCE(reposts, 0) FROM items ` + strings.TrimSpace(where)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		var it Item
		var pub int64
		var mention int
		if err := rows.Scan(&it.ID, &it.Source, &it.ExtID, &it.Title, &it.URL, &it.DiscussURL,
			&it.Author, &it.Text, &pub, &it.Score, &it.Summary, &it.Priority, &mention, &it.Metrics,
			&it.Points, &it.Comments, &it.Reposts); err != nil {
			return nil, err
		}
		it.Mention = mention != 0
		if pub > 0 {
			it.Published = time.Unix(pub, 0).UTC()
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// placeholders returns n comma-separated SQL placeholders.
func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func bit(b bool) int {
	if b {
		return 1
	}
	return 0
}
