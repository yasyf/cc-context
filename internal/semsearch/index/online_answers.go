package index

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	_ "modernc.org/sqlite" // Registers the SQLite driver with database/sql.

	"github.com/yasyf/cc-context/internal/semsearch"
	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

const onlineAnswerFormat = 1

var errStoreRevCASLost = errors.New("online answer store revision changed concurrently")

var onlineAnswerSchema = []string{
	`CREATE TABLE IF NOT EXISTS docs(id TEXT PRIMARY KEY, path TEXT NOT NULL, digest TEXT NOT NULL, title TEXT NOT NULL DEFAULT '', body TEXT NOT NULL DEFAULT '')`,
	`CREATE TABLE IF NOT EXISTS chunks(cid INTEGER PRIMARY KEY, doc_id TEXT NOT NULL, ordinal INTEGER NOT NULL, start_line INTEGER NOT NULL, end_line INTEGER NOT NULL, ntok INTEGER NOT NULL, vec BLOB NOT NULL)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS chunks_doc_ordinal ON chunks(doc_id, ordinal)`,
	`CREATE TABLE IF NOT EXISTS corpus_stats(id INTEGER PRIMARY KEY CHECK (id = 1), chunk_count INTEGER NOT NULL, total_tokens INTEGER NOT NULL, rev INTEGER NOT NULL DEFAULT 0)`,
	`INSERT OR IGNORE INTO corpus_stats(id, chunk_count, total_tokens, rev) VALUES (1, 0, 0, 0)`,
	`CREATE TABLE IF NOT EXISTS feed_cursor(id INTEGER PRIMARY KEY CHECK (id = 1), epoch TEXT NOT NULL, seq INTEGER NOT NULL)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS fts USING fts5(body, content='', contentless_delete=1, tokenize="unicode61 tokenchars '_'")`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS fts_vocab USING fts5vocab(fts, instance)`,
}

// OnlineAnswerIndex holds one consistent snapshot of the online answer store for ranking.
type OnlineAnswerIndex struct {
	chunks     []semsearch.Chunk
	vectors    [][]float32
	lengths    []int
	totalLen   int
	postingsMu sync.RWMutex
	postings   map[string][]rank.BM25Posting
	denseOnce  sync.Once
	dense      atomic.Pointer[denseCodes]
}

var (
	_ rank.AnswerCorpus = (*OnlineAnswerIndex)(nil)
	_ rank.BM25Source   = (*OnlineAnswerIndex)(nil)
)

type onlinePostings []rank.BM25Posting

func (p onlinePostings) Len() int                  { return len(p) }
func (p onlinePostings) At(i int) rank.BM25Posting { return p[i] }

// Len counts the chunk rows in the loaded snapshot.
func (m *OnlineAnswerIndex) Len() int { return len(m.chunks) }

// OrderSize counts the score positions in the loaded snapshot.
func (m *OnlineAnswerIndex) OrderSize() int { return len(m.chunks) }

// TotalLength is the sum of BM25 token counts across the snapshot's chunk rows.
func (m *OnlineAnswerIndex) TotalLength() int { return m.totalLen }

// DocumentLength returns the stored BM25 token count for chunk row i.
func (m *OnlineAnswerIndex) DocumentLength(i int) int { return m.lengths[i] }

// Position maps each chunk row to its canonical index in the snapshot.
func (m *OnlineAnswerIndex) Position(i int) int { return i }

// Chunk returns the path and line span for chunk row i.
func (m *OnlineAnswerIndex) Chunk(i int) semsearch.Chunk { return m.chunks[i] }

// Postings returns the sorted BM25 postings for term from the snapshot.
func (m *OnlineAnswerIndex) Postings(term string) rank.BM25Postings {
	m.postingsMu.RLock()
	list := m.postings[term]
	m.postingsMu.RUnlock()
	return onlinePostings(list)
}

func (m *OnlineAnswerIndex) missingPostings(terms []string) []string {
	m.postingsMu.RLock()
	defer m.postingsMu.RUnlock()
	var missing []string
	seen := make(map[string]struct{}, len(terms))
	for _, term := range terms {
		if _, dup := seen[term]; dup {
			continue
		}
		seen[term] = struct{}{}
		if _, ok := m.postings[term]; !ok {
			missing = append(missing, term)
		}
	}
	return missing
}

func (m *OnlineAnswerIndex) mergePostings(loaded map[string][]rank.BM25Posting) {
	m.postingsMu.Lock()
	if m.postings == nil {
		m.postings = make(map[string][]rank.BM25Posting, len(loaded))
	}
	for term, list := range loaded {
		m.postings[term] = list
	}
	m.postingsMu.Unlock()
}

// GetScores computes ccx's BM25 scores over the snapshot's postings and lengths.
func (m *OnlineAnswerIndex) GetScores(tokens []string) []float64 {
	return rank.ScoreBM25(tokens, m)
}

// HasUnexcluded reports whether the snapshot contains at least one document not in excluded.
func (m *OnlineAnswerIndex) HasUnexcluded(excluded []string) bool {
	if len(m.chunks) == 0 {
		return false
	}
	if len(excluded) == 0 {
		return true
	}
	skip := make(map[string]bool, len(excluded))
	for _, id := range excluded {
		skip[id] = true
	}
	for _, c := range m.chunks {
		id := strings.TrimSuffix(c.Path, ".md")
		if !skip[id] && !skip[ShortAnswerID(id)] {
			return true
		}
	}
	return false
}

type onlineAnswerStore struct {
	db *sql.DB
}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type onlineSchemaState struct {
	hasTitle       bool
	hasBody        bool
	hasRev         bool
	hasCursorTable bool
}

type onlineStoreState struct {
	rev       int64
	cursor    AnswerFeedCursor
	hasCursor bool
}

type storedOnlineDoc struct {
	path   string
	digest string
	title  string
	body   string
}

type rekeyOnlineDoc struct {
	oldID  string
	newID  string
	digest string
	title  string
	body   string
}

type preparedOnlineChunk struct {
	startLine int
	endLine   int
	ntok      int
	ftsBody   string
	vec       []byte
}

type preparedOnlineDoc struct {
	id     string
	path   string
	digest string
	title  string
	body   string
	chunks []preparedOnlineChunk
}

type snapshotMember struct {
	path   string
	digest string
	answer OnlineAnswer
}

type snapshotFilter struct {
	reset   bool
	exclude map[string]bool
	allow   map[string]snapshotMember
	overlay map[string]OnlineAnswer
}

type onlineSyncStats struct {
	fullDocDiffs int
	deltaLookups int
	embeddedDocs int
	writes       int
}

type scannedOnlineChunks struct {
	chunks      []semsearch.Chunk
	vectors     [][]float32
	lengths     []int
	cids        map[int64]int
	totalTokens int
	allChunks   int
	allTokens   int
}

type queryTermRecorder struct {
	terms []string
}

func (*queryTermRecorder) Len() int                                { return 0 }
func (*queryTermRecorder) Chunk(int) semsearch.Chunk               { panic("unreachable") }
func (*queryTermRecorder) DenseTop([]float32, int) []rank.DenseHit { panic("unreachable") }
func (r *queryTermRecorder) GetScores(tokens []string) []float64 {
	r.terms = slices.Clone(tokens)
	return nil
}

func bm25QueryTerms(query string) []string {
	var rec queryTermRecorder
	rank.Answers(query, nil, &rec, 1)
	return rec.terms
}

func onlineAnswerIdentity(filter, model string, chunker Chunker, dims int) string {
	return contentHash(fmt.Sprintf("%d %q %q docs %q %d", onlineAnswerFormat, filter, model, chunker.ID(), dims))
}

func onlineAnswerPath(root, filter, model string, chunker Chunker, dims int) string {
	return filepath.Join(root, "ccx", "answers-"+onlineAnswerIdentity(filter, model, chunker, dims)+".sqlite")
}

func onlineAnswerDSN(path string) (string, error) {
	return onlineAnswerDSNWith(path, []string{"busy_timeout(30000)", "synchronous(NORMAL)", "cache_size(-65536)"})
}

func onlineAnswerReaderDSN(path string) (string, error) {
	return onlineAnswerDSNWith(path, []string{"busy_timeout(30000)", "query_only(ON)", "cache_size(-65536)"})
}

func onlineAnswerDSNWith(path string, pragmas []string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	slash := filepath.ToSlash(abs)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash}
	q := url.Values{}
	for _, pragma := range pragmas {
		q.Add("_pragma", pragma)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// HasOnlineAnswers reports whether root holds any online answer database file.
func HasOnlineAnswers(root string) (bool, error) {
	entries, err := os.ReadDir(filepath.Join(root, "ccx")) // #nosec G703 -- fixed child under the configured cache root
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "answers-") && strings.HasSuffix(entry.Name(), ".sqlite") {
			return true, nil
		}
	}
	return false, nil
}

// SyncOnlineAnswers reconciles the online answer SQLite store in place from a zero cursor.
func SyncOnlineAnswers(ctx context.Context, emb Embedder, feed OnlineAnswerFeed, root string, chunker Chunker, model string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path := onlineAnswerPath(root, feed.Filter, model, chunker, emb.Dims())
	store, _, _, _, err := openAndSyncOnlineAnswers(ctx, emb, feed, path, chunker, -1, true)
	if err != nil || store == nil {
		return err
	}
	return store.close()
}

// SyncOnlineAnswersCapped applies feed changes inline when embeds stay within maxInlineDelta (or always when negative).
func SyncOnlineAnswersCapped(ctx context.Context, emb Embedder, feed OnlineAnswerFeed, root string, chunker Chunker, model string, maxInlineDelta int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path := onlineAnswerPath(root, feed.Filter, model, chunker, emb.Dims())
	store, _, _, _, err := openAndSyncOnlineAnswers(ctx, emb, feed, path, chunker, maxInlineDelta, false)
	if err != nil || store == nil {
		return err
	}
	return store.close()
}

// LoadOnlineAnswers syncs from the feed when embeds stay within maxInlineDelta (or always when negative), then loads a ranking snapshot for query.
func LoadOnlineAnswers(ctx context.Context, emb Embedder, feed OnlineAnswerFeed, root string, chunker Chunker, model, query string, maxInlineDelta int) (*OnlineAnswerIndex, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := onlineAnswerPath(root, feed.Filter, model, chunker, emb.Dims())
	var idx *OnlineAnswerIndex
	err := withVerifiedOnlineSnapshot(ctx, emb, feed, path, chunker, query, maxInlineDelta, func(_ *sql.Tx, got *OnlineAnswerIndex, _ *snapshotFilter) error {
		idx = got
		return nil
	})
	if err != nil {
		return nil, err
	}
	return idx, nil
}

// MatchOnlineAnswers syncs from the feed, invokes rankFn on one consistent read snapshot, and hydrates the returned answer IDs in the same transaction.
func MatchOnlineAnswers(ctx context.Context, emb Embedder, feed OnlineAnswerFeed, root string, chunker Chunker, model, query string, maxInlineDelta int, rankFn func(*OnlineAnswerIndex) ([]string, error)) ([]OnlineAnswer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := onlineAnswerPath(root, feed.Filter, model, chunker, emb.Dims())
	var answers []OnlineAnswer
	err := withVerifiedOnlineSnapshot(ctx, emb, feed, path, chunker, query, maxInlineDelta, func(tx *sql.Tx, idx *OnlineAnswerIndex, filter *snapshotFilter) error {
		if idx.Len() == 0 {
			return nil
		}
		ids, err := rankFn(idx)
		if err != nil || len(ids) == 0 {
			return err
		}
		answers, err = hydrateOnlineAnswers(ctx, tx, ids, filter)
		return err
	})
	if err != nil {
		return nil, err
	}
	return answers, nil
}

func withVerifiedOnlineSnapshot(
	ctx context.Context,
	emb Embedder,
	feed OnlineAnswerFeed,
	path string,
	chunker Chunker,
	query string,
	maxInlineDelta int,
	use func(tx *sql.Tx, idx *OnlineAnswerIndex, filter *snapshotFilter) error,
) (err error) {
	var store *onlineAnswerStore
	defer func() {
		if store != nil {
			err = errors.Join(err, store.close())
		}
	}()

	const maxAttempts = 4
	for attempt := range maxAttempts {
		nextStore, syncedRev, filter, _, syncErr := syncOnlineAnswersStore(ctx, store, emb, feed, path, chunker, maxInlineDelta, false)
		if syncErr != nil {
			return syncErr
		}
		store = nextStore
		if store == nil {
			return use(nil, &OnlineAnswerIndex{}, nil)
		}
		tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		txState, err := readOnlineStoreState(ctx, tx)
		if err != nil {
			return errors.Join(err, rollbackReadTx(tx))
		}
		if txState.rev != syncedRev {
			if attempt+1 < maxAttempts {
				if rbErr := rollbackReadTx(tx); rbErr != nil {
					return rbErr
				}
				feed.ColdReset = nil
				continue
			}
			if filter == nil || !filter.reset {
				return errors.Join(errStoreRevCASLost, rollbackReadTx(tx))
			}
		}
		idx, err := snapshotWithTx(ctx, tx, query, emb.Dims(), filter)
		if err != nil {
			return errors.Join(err, rollbackReadTx(tx))
		}
		return errors.Join(use(tx, idx, filter), rollbackReadTx(tx))
	}
	return errStoreRevCASLost
}

func openAndSyncOnlineAnswers(ctx context.Context, emb Embedder, feed OnlineAnswerFeed, path string, chunker Chunker, maxInlineDelta int, reconcile bool) (*onlineAnswerStore, int64, *snapshotFilter, onlineSyncStats, error) {
	return syncOnlineAnswersStore(ctx, nil, emb, feed, path, chunker, maxInlineDelta, reconcile)
}

func syncOnlineAnswersStore(ctx context.Context, store *onlineAnswerStore, emb Embedder, feed OnlineAnswerFeed, path string, chunker Chunker, maxInlineDelta int, reconcile bool) (*onlineAnswerStore, int64, *snapshotFilter, onlineSyncStats, error) {
	var stats onlineSyncStats
	ownedStore := store == nil
	coldReset := feed.ColdReset
	cleanup := func(err error) (*onlineAnswerStore, int64, *snapshotFilter, onlineSyncStats, error) {
		if ownedStore && store != nil {
			err = errors.Join(err, store.close())
		}
		return nil, 0, nil, stats, err
	}

	for attempt := range 2 {
		if err := ctx.Err(); err != nil {
			return cleanup(err)
		}
		if store == nil {
			_, statErr := os.Stat(path) // #nosec G703 -- fixed SQLite file in the configured cache's SHA-256 namespace
			if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
				return cleanup(statErr)
			}
			if !errors.Is(statErr, os.ErrNotExist) {
				var err error
				store, err = openOnlineAnswers(ctx, path)
				if err != nil {
					return cleanup(err)
				}
			}
		}

		var observed onlineStoreState
		if store != nil {
			coldReset = nil
			var err error
			observed, err = readOnlineStoreState(ctx, store.db)
			if err != nil {
				return cleanup(err)
			}
		}

		var (
			changes []AnswerChange
			next    AnswerFeedCursor
			reset   bool
			err     error
		)
		if store == nil && coldReset != nil {
			changes, next, reset = coldReset.Changes, coldReset.Next, true
			coldReset = nil
		} else {
			since := observed.cursor
			if reconcile {
				since = AnswerFeedCursor{}
			}
			changes, next, reset, err = feed.Source.AnswerChanges(ctx, since)
			if err != nil {
				return cleanup(err)
			}
		}

		if store == nil {
			members := filterMemberChanges(changes)
			if len(members) == 0 {
				return nil, 0, nil, stats, nil
			}
			if maxInlineDelta >= 0 && len(members) > maxInlineDelta {
				return nil, 0, nil, stats, nil
			}
			prepared, err := prepareFeedAnswers(ctx, emb, members, chunker)
			if err != nil {
				return cleanup(err)
			}
			stats.embeddedDocs += len(prepared)
			store, err = openOnlineAnswers(ctx, path)
			if err != nil {
				return cleanup(err)
			}
			newRev, err := store.applyFeedUpdate(ctx, 0, next, nil, nil, prepared, nil)
			if errors.Is(err, errStoreRevCASLost) {
				continue
			}
			if err != nil {
				return cleanup(err)
			}
			stats.writes++
			return store, newRev, nil, stats, nil
		}

		if !reset && len(changes) == 0 {
			if (observed.hasCursor && observed.cursor == next) || (!observed.hasCursor && next.Epoch == "") {
				return store, observed.rev, nil, stats, nil
			}
			newRev, err := store.applyFeedUpdate(ctx, observed.rev, next, nil, nil, nil, nil)
			if errors.Is(err, errStoreRevCASLost) {
				if attempt == 0 {
					continue
				}
				return store, observed.rev, nil, stats, nil
			}
			if err != nil {
				return cleanup(err)
			}
			stats.writes++
			return store, newRev, nil, stats, nil
		}

		var (
			toEmbed     []AnswerChange
			metaUpdates []AnswerChange
			rekeys      []rekeyOnlineDoc
			toDelete    []string
			filter      *snapshotFilter
		)

		if reset {
			stats.fullDocDiffs++
			stored, err := store.readDocs(ctx)
			if err != nil {
				return cleanup(err)
			}
			toEmbed, metaUpdates, rekeys, toDelete, filter = diffResetChanges(changes, stored)
		} else {
			deduped := dedupeChanges(changes)
			ids := make([]string, len(deduped))
			for i, c := range deduped {
				ids[i] = c.ID
			}
			stats.deltaLookups += len(ids)
			existing, err := store.readDocsByIDs(ctx, ids)
			if err != nil {
				return cleanup(err)
			}
			toEmbed, metaUpdates, toDelete, filter = diffDeltaChanges(deduped, existing)
		}

		if maxInlineDelta >= 0 && len(toEmbed) > maxInlineDelta {
			return store, observed.rev, filter, stats, nil
		}

		if len(toEmbed) == 0 && len(metaUpdates) == 0 && len(rekeys) == 0 && len(toDelete) == 0 {
			if (observed.hasCursor && observed.cursor == next) || (!observed.hasCursor && next.Epoch == "") {
				return store, observed.rev, nil, stats, nil
			}
		}

		prepared, err := prepareFeedAnswers(ctx, emb, toEmbed, chunker)
		if err != nil {
			return cleanup(err)
		}
		stats.embeddedDocs += len(prepared)
		newRev, err := store.applyFeedUpdate(ctx, observed.rev, next, toDelete, rekeys, prepared, metaUpdates)
		if errors.Is(err, errStoreRevCASLost) {
			if attempt == 0 {
				continue
			}
			return store, observed.rev, filter, stats, nil
		}
		if err != nil {
			return cleanup(err)
		}
		stats.writes++
		return store, newRev, nil, stats, nil
	}
	return store, 0, nil, stats, nil
}

func openOnlineAnswers(ctx context.Context, path string) (*onlineAnswerStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil { // #nosec G703 -- fixed ccx directory under the configured cache root
		return nil, fmt.Errorf("create online answer cache: %w", err)
	}
	if err := createOnlineAnswers(ctx, path); err != nil {
		return nil, err
	}
	store, err := connectOnlineAnswers(path)
	if err != nil {
		return nil, err
	}
	if err := store.ensureSchema(ctx); err != nil {
		return nil, errors.Join(err, store.close())
	}
	return store, nil
}

// createOnlineAnswers builds a missing store in a private temp file and links
// it into place: switching a shared new file to WAL fails at once for the
// losing process, since SQLite skips the busy handler for that lock upgrade.
func createOnlineAnswers(ctx context.Context, path string) error {
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) { // #nosec G703 -- fixed SQLite file in the configured cache's SHA-256 namespace
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp") // #nosec G703 -- fixed ccx directory under the configured cache root
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }() // #nosec G703 -- temp file this call created
	if err := tmp.Close(); err != nil {
		return err
	}
	store, err := connectOnlineAnswers(name)
	if err != nil {
		return err
	}
	if err := errors.Join(store.initSchema(ctx), store.close()); err != nil {
		return err
	}
	if err := os.Link(name, path); err != nil && !errors.Is(err, os.ErrExist) { // #nosec G703 -- fixed SQLite file in the configured cache's SHA-256 namespace
		return err
	}
	return nil
}

func connectOnlineAnswers(path string) (*onlineAnswerStore, error) {
	dsn, err := onlineAnswerDSN(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &onlineAnswerStore{db: db}, nil
}

func (s *onlineAnswerStore) close() error { return s.db.Close() }

func (s *onlineAnswerStore) initSchema(ctx context.Context) error {
	var mode string
	if err := s.db.QueryRowContext(ctx, `PRAGMA journal_mode=WAL`).Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return fmt.Errorf("online answer journal mode is %q", mode)
	}
	return s.write(ctx, func(conn *sql.Conn) error {
		for _, stmt := range onlineAnswerSchema {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	})
}

func inspectOnlineSchema(ctx context.Context, q sqlQuerier) (onlineSchemaState, error) {
	docRows, err := q.QueryContext(ctx, `PRAGMA table_info(docs)`)
	if err != nil {
		return onlineSchemaState{}, err
	}
	var state onlineSchemaState
	for docRows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := docRows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return onlineSchemaState{}, errors.Join(err, docRows.Close())
		}
		switch name {
		case "title":
			state.hasTitle = true
		case "body":
			state.hasBody = true
		}
	}
	if err := errors.Join(docRows.Err(), docRows.Close()); err != nil {
		return onlineSchemaState{}, err
	}

	statRows, err := q.QueryContext(ctx, `PRAGMA table_info(corpus_stats)`)
	if err != nil {
		return onlineSchemaState{}, err
	}
	for statRows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := statRows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return onlineSchemaState{}, errors.Join(err, statRows.Close())
		}
		if name == "rev" {
			state.hasRev = true
		}
	}
	if err := errors.Join(statRows.Err(), statRows.Close()); err != nil {
		return onlineSchemaState{}, err
	}

	var count int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'feed_cursor'`).Scan(&count); err != nil {
		return onlineSchemaState{}, err
	}
	state.hasCursorTable = count == 1
	return state, nil
}

func (s *onlineAnswerStore) ensureSchema(ctx context.Context) error {
	state, err := inspectOnlineSchema(ctx, s.db)
	if err != nil {
		return err
	}
	if state.hasTitle && state.hasBody && state.hasRev && state.hasCursorTable {
		return nil
	}
	return s.write(ctx, func(conn *sql.Conn) error {
		cur, err := inspectOnlineSchema(ctx, conn)
		if err != nil {
			return err
		}
		if !cur.hasTitle {
			if _, err := conn.ExecContext(ctx, `ALTER TABLE docs ADD COLUMN title TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
		if !cur.hasBody {
			if _, err := conn.ExecContext(ctx, `ALTER TABLE docs ADD COLUMN body TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
		if !cur.hasRev {
			if _, err := conn.ExecContext(ctx, `ALTER TABLE corpus_stats ADD COLUMN rev INTEGER NOT NULL DEFAULT 1`); err != nil {
				return err
			}
		}
		if !cur.hasCursorTable {
			if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS feed_cursor(id INTEGER PRIMARY KEY CHECK (id = 1), epoch TEXT NOT NULL, seq INTEGER NOT NULL)`); err != nil {
				return err
			}
		}
		return nil
	})
}

func readOnlineStoreState(ctx context.Context, q sqlQuerier) (onlineStoreState, error) {
	var rev int64
	var epoch sql.NullString
	var seq sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT cs.rev, fc.epoch, fc.seq FROM corpus_stats cs LEFT JOIN feed_cursor fc ON fc.id = cs.id WHERE cs.id = 1`).Scan(&rev, &epoch, &seq)
	if err != nil {
		return onlineStoreState{}, err
	}
	if rev < 0 {
		return onlineStoreState{}, fmt.Errorf("online answer store revision %d is negative", rev)
	}
	if !epoch.Valid && !seq.Valid {
		return onlineStoreState{rev: rev}, nil
	}
	if !epoch.Valid || !seq.Valid {
		return onlineStoreState{}, fmt.Errorf("online answer feed cursor row is incomplete")
	}
	if seq.Int64 < 0 {
		return onlineStoreState{}, fmt.Errorf("online answer feed cursor seq %d is negative", seq.Int64)
	}
	return onlineStoreState{
		rev:       rev,
		hasCursor: true,
		cursor:    AnswerFeedCursor{Epoch: epoch.String, Seq: uint64(seq.Int64)},
	}, nil
}

func rollbackReadTx(tx *sql.Tx) error {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return err
	}
	return nil
}

func (s *onlineAnswerStore) write(ctx context.Context, apply func(*sql.Conn) error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()
	if err := apply(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return err
	}
	committed = true
	return nil
}

func (s *onlineAnswerStore) readDocs(ctx context.Context) (docs map[string]storedOnlineDoc, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, path, digest, title, body FROM docs`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	return scanOnlineDocs(rows)
}

func readOnlineDocsTx(ctx context.Context, tx *sql.Tx) (docs map[string]storedOnlineDoc, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, path, digest, title, body FROM docs`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	return scanOnlineDocs(rows)
}

func scanOnlineDocs(rows *sql.Rows) (map[string]storedOnlineDoc, error) {
	docs := map[string]storedOnlineDoc{}
	for rows.Next() {
		var id string
		var doc storedOnlineDoc
		if err := rows.Scan(&id, &doc.path, &doc.digest, &doc.title, &doc.body); err != nil {
			return nil, err
		}
		docs[id] = doc
	}
	return docs, rows.Err()
}

func (s *onlineAnswerStore) readDocsByIDs(ctx context.Context, ids []string) (docs map[string]storedOnlineDoc, err error) {
	if len(ids) == 0 {
		return map[string]storedOnlineDoc{}, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rollbackReadTx(tx)) }()
	stmt, err := tx.PrepareContext(ctx, `SELECT path, digest, title, body FROM docs WHERE id = ?`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, stmt.Close()) }()
	docs = make(map[string]storedOnlineDoc, len(ids))
	for _, id := range ids {
		var doc storedOnlineDoc
		err := stmt.QueryRowContext(ctx, id).Scan(&doc.path, &doc.digest, &doc.title, &doc.body)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		docs[id] = doc
	}
	return docs, nil
}

func dedupeChanges(changes []AnswerChange) []AnswerChange {
	if len(changes) <= 1 {
		return changes
	}
	pos := make(map[string]int, len(changes))
	out := make([]AnswerChange, 0, len(changes))
	for _, c := range changes {
		if idx, ok := pos[c.ID]; ok {
			out[idx] = c
			continue
		}
		pos[c.ID] = len(out)
		out = append(out, c)
	}
	return out
}

func filterMemberChanges(changes []AnswerChange) []AnswerChange {
	deduped := dedupeChanges(changes)
	members := make([]AnswerChange, 0, len(deduped))
	for _, c := range deduped {
		if c.Member {
			members = append(members, c)
		}
	}
	return members
}

func diffResetChanges(changes []AnswerChange, stored map[string]storedOnlineDoc) (toEmbed, metaUpdates []AnswerChange, rekeys []rekeyOnlineDoc, toDelete []string, filter *snapshotFilter) {
	members := filterMemberChanges(changes)
	seenStored := make(map[string]bool, len(members))
	unmatched := make([]AnswerChange, 0)
	allow := make(map[string]snapshotMember, len(members))

	for _, c := range members {
		wantPath := answerPath(c.ID)
		cur, ok := stored[c.ID]
		if !ok {
			unmatched = append(unmatched, c)
			continue
		}
		seenStored[c.ID] = true
		allow[c.ID] = snapshotMember{
			path:   wantPath,
			digest: c.TextDigest,
			answer: OnlineAnswer{ID: c.ID, Title: c.Title, Body: c.Body},
		}
		if cur.digest != c.TextDigest || cur.path != wantPath {
			toEmbed = append(toEmbed, c)
		} else if cur.title != c.Title || cur.body != c.Body {
			metaUpdates = append(metaUpdates, c)
		}
	}

	for _, c := range unmatched {
		wantPath := answerPath(c.ID)
		short := ShortAnswerID(c.ID)
		if short != c.ID {
			if cur, ok := stored[short]; ok && !seenStored[short] && cur.digest == c.TextDigest && cur.path == wantPath {
				seenStored[short] = true
				allow[short] = snapshotMember{
					path:   wantPath,
					digest: c.TextDigest,
					answer: OnlineAnswer{ID: c.ID, Title: c.Title, Body: c.Body},
				}
				rekeys = append(rekeys, rekeyOnlineDoc{
					oldID:  short,
					newID:  c.ID,
					digest: c.TextDigest,
					title:  c.Title,
					body:   c.Body,
				})
				continue
			}
		}
		allow[c.ID] = snapshotMember{
			path:   wantPath,
			digest: c.TextDigest,
			answer: OnlineAnswer{ID: c.ID, Title: c.Title, Body: c.Body},
		}
		toEmbed = append(toEmbed, c)
	}

	for id := range stored {
		if !seenStored[id] {
			toDelete = append(toDelete, id)
		}
	}
	slices.Sort(toDelete)
	filter = &snapshotFilter{reset: true, allow: allow}
	return toEmbed, metaUpdates, rekeys, toDelete, filter
}

func diffDeltaChanges(changes []AnswerChange, existing map[string]storedOnlineDoc) (toEmbed, metaUpdates []AnswerChange, toDelete []string, filter *snapshotFilter) {
	exclude := make(map[string]bool)
	overlay := make(map[string]OnlineAnswer)

	for _, c := range changes {
		cur, ok := existing[c.ID]
		if !c.Member {
			exclude[c.ID] = true
			if ok {
				toDelete = append(toDelete, c.ID)
			}
			continue
		}
		wantPath := answerPath(c.ID)
		if ok && cur.digest == c.TextDigest && cur.path == wantPath {
			if cur.title != c.Title || cur.body != c.Body {
				metaUpdates = append(metaUpdates, c)
				overlay[c.ID] = OnlineAnswer{ID: c.ID, Title: c.Title, Body: c.Body}
			}
			continue
		}
		if ok {
			exclude[c.ID] = true
		}
		toEmbed = append(toEmbed, c)
	}
	slices.Sort(toDelete)
	filter = &snapshotFilter{exclude: exclude, overlay: overlay}
	return toEmbed, metaUpdates, toDelete, filter
}

func prepareFeedAnswers(ctx context.Context, emb Embedder, changes []AnswerChange, chunker Chunker) ([]preparedOnlineDoc, error) {
	if len(changes) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(changes)
	slices.SortFunc(sorted, func(a, b AnswerChange) int {
		if order := strings.Compare(answerPath(a.ID), answerPath(b.ID)); order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
	raw := make([][]semsearch.Chunk, len(sorted))
	var texts []string
	for i, item := range sorted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunks, err := chunkAnswerChange(ctx, item, chunker)
		if err != nil {
			return nil, err
		}
		raw[i] = chunks
		for _, c := range chunks {
			texts = append(texts, c.Content)
		}
	}
	var vectors [][]float32
	if len(texts) > 0 {
		var err error
		vectors, err = encodeAll(ctx, emb, texts)
		if err != nil {
			return nil, err
		}
		if len(vectors) != len(texts) {
			return nil, fmt.Errorf("online answer embedding count mismatch: got %d want %d", len(vectors), len(texts))
		}
	}
	dims := emb.Dims()
	prepared := make([]preparedOnlineDoc, len(sorted))
	pos := 0
	for i, item := range sorted {
		chunks := make([]preparedOnlineChunk, len(raw[i]))
		for j, c := range raw[i] {
			vec := vectors[pos]
			pos++
			if len(vec) != dims {
				return nil, fmt.Errorf("online answer embedding dimensions mismatch: got %d want %d", len(vec), dims)
			}
			tokens := rank.Tokenize(rank.EnrichForBM25(c))
			chunks[j] = preparedOnlineChunk{
				startLine: c.StartLine,
				endLine:   c.EndLine,
				ntok:      len(tokens),
				ftsBody:   strings.Join(tokens, " "),
				vec:       encodeVectorLE(vec),
			}
		}
		prepared[i] = preparedOnlineDoc{
			id:     item.ID,
			path:   answerPath(item.ID),
			digest: item.TextDigest,
			title:  item.Title,
			body:   item.Body,
			chunks: chunks,
		}
	}
	return prepared, nil
}

func (s *onlineAnswerStore) applyFeedUpdate(
	ctx context.Context,
	expectedRev int64,
	nextCursor AnswerFeedCursor,
	deletes []string,
	rekeys []rekeyOnlineDoc,
	upserts []preparedOnlineDoc,
	metaUpdates []AnswerChange,
) (int64, error) {
	if nextCursor.Seq > math.MaxInt64 {
		return 0, fmt.Errorf("online answer feed cursor seq %d overflows int64", nextCursor.Seq)
	}
	nextSeq := int64(nextCursor.Seq)
	var newRev int64
	err := s.write(ctx, func(conn *sql.Conn) (err error) {
		var curRev int64
		if err := conn.QueryRowContext(ctx, `SELECT rev FROM corpus_stats WHERE id = 1`).Scan(&curRev); err != nil {
			return err
		}
		if curRev != expectedRev {
			return errStoreRevCASLost
		}

		stmts := make([]*sql.Stmt, 0, 11)
		defer func() {
			for _, st := range stmts {
				err = errors.Join(err, st.Close())
			}
		}()
		prep := func(q string) (*sql.Stmt, error) {
			st, err := conn.PrepareContext(ctx, q)
			if err != nil {
				return nil, err
			}
			stmts = append(stmts, st)
			return st, nil
		}

		var deltaChunks, deltaTokens int64
		var existsDoc, chunkStats, delFTS, delChunks, delDoc *sql.Stmt
		removeDocChunks := func(id string) error {
			var oldCount, oldTokens int64
			if err := chunkStats.QueryRowContext(ctx, id).Scan(&oldCount, &oldTokens); err != nil {
				return err
			}
			deltaChunks -= oldCount
			deltaTokens -= oldTokens
			if _, err := delFTS.ExecContext(ctx, id); err != nil {
				return err
			}
			if _, err := delChunks.ExecContext(ctx, id); err != nil {
				return err
			}
			return nil
		}

		if len(deletes) > 0 || len(upserts) > 0 {
			existsDoc, err = prep(`SELECT 1 FROM docs WHERE id = ?`)
			if err != nil {
				return err
			}
			chunkStats, err = prep(`SELECT count(*), coalesce(sum(ntok), 0) FROM chunks WHERE doc_id = ?`)
			if err != nil {
				return err
			}
			delFTS, err = prep(`DELETE FROM fts WHERE rowid IN (SELECT cid FROM chunks WHERE doc_id = ?)`)
			if err != nil {
				return err
			}
			delChunks, err = prep(`DELETE FROM chunks WHERE doc_id = ?`)
			if err != nil {
				return err
			}
			delDoc, err = prep(`DELETE FROM docs WHERE id = ?`)
			if err != nil {
				return err
			}
		}

		for _, id := range deletes {
			var one int
			err := existsDoc.QueryRowContext(ctx, id).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if err := removeDocChunks(id); err != nil {
				return err
			}
			if _, err := delDoc.ExecContext(ctx, id); err != nil {
				return err
			}
		}

		if len(rekeys) > 0 {
			rekeyDoc, err := prep(`UPDATE docs SET id = ?, title = ?, body = ? WHERE id = ? AND digest = ?`)
			if err != nil {
				return err
			}
			rekeyChunks, err := prep(`UPDATE chunks SET doc_id = ? WHERE doc_id = ?`)
			if err != nil {
				return err
			}
			for _, r := range rekeys {
				res, err := rekeyDoc.ExecContext(ctx, r.newID, r.title, r.body, r.oldID, r.digest)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if n != 1 {
					return fmt.Errorf("rekey online answer %s -> %s affected %d rows", r.oldID, r.newID, n)
				}
				if _, err := rekeyChunks.ExecContext(ctx, r.newID, r.oldID); err != nil {
					return err
				}
			}
		}

		if len(upserts) > 0 {
			upsertDoc, err := prep(`INSERT INTO docs(id, path, digest, title, body) VALUES(?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET path = excluded.path, digest = excluded.digest, title = excluded.title, body = excluded.body`)
			if err != nil {
				return err
			}
			insChunk, err := prep(`INSERT INTO chunks(doc_id, ordinal, start_line, end_line, ntok, vec) VALUES(?, ?, ?, ?, ?, ?)`)
			if err != nil {
				return err
			}
			insFTS, err := prep(`INSERT INTO fts(rowid, body) VALUES(?, ?)`)
			if err != nil {
				return err
			}
			for _, p := range upserts {
				var one int
				err := existsDoc.QueryRowContext(ctx, p.id).Scan(&one)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if err == nil {
					if err := removeDocChunks(p.id); err != nil {
						return err
					}
				}
				if _, err := upsertDoc.ExecContext(ctx, p.id, p.path, p.digest, p.title, p.body); err != nil {
					return err
				}
				for ordinal, c := range p.chunks {
					res, err := insChunk.ExecContext(ctx, p.id, ordinal, c.startLine, c.endLine, c.ntok, c.vec)
					if err != nil {
						return err
					}
					cid, err := res.LastInsertId()
					if err != nil {
						return err
					}
					if _, err := insFTS.ExecContext(ctx, cid, c.ftsBody); err != nil {
						return err
					}
					deltaChunks++
					deltaTokens += int64(c.ntok)
				}
			}
		}

		if len(metaUpdates) > 0 {
			updMeta, err := prep(`UPDATE docs SET title = ?, body = ? WHERE id = ?`)
			if err != nil {
				return err
			}
			for _, m := range metaUpdates {
				if _, err := updMeta.ExecContext(ctx, m.Title, m.Body, m.ID); err != nil {
					return err
				}
			}
		}

		if _, err := conn.ExecContext(ctx, `UPDATE corpus_stats SET chunk_count = chunk_count + ?, total_tokens = total_tokens + ?, rev = rev + 1 WHERE id = 1`, deltaChunks, deltaTokens); err != nil {
			return err
		}

		if nextCursor.Epoch != "" {
			if _, err := conn.ExecContext(ctx, `INSERT INTO feed_cursor(id, epoch, seq) VALUES(1, ?, ?) ON CONFLICT(id) DO UPDATE SET epoch = excluded.epoch, seq = excluded.seq`, nextCursor.Epoch, nextSeq); err != nil {
				return err
			}
		} else {
			if _, err := conn.ExecContext(ctx, `DELETE FROM feed_cursor WHERE id = 1`); err != nil {
				return err
			}
		}
		newRev = curRev + 1
		return nil
	})
	return newRev, err
}

func snapshotWithTx(ctx context.Context, tx *sql.Tx, query string, dims int, filter *snapshotFilter) (*OnlineAnswerIndex, error) {
	scanned, err := scanOnlineChunks(ctx, tx, dims, filter)
	if err != nil {
		return nil, err
	}
	var chunkCount, allTokens int
	if err := tx.QueryRowContext(ctx, `SELECT chunk_count, total_tokens FROM corpus_stats WHERE id = 1`).Scan(&chunkCount, &allTokens); err != nil {
		return nil, err
	}
	if chunkCount != scanned.allChunks || allTokens != scanned.allTokens {
		return nil, fmt.Errorf("online answer corpus stats mismatch: stats=(%d,%d) actual=(%d,%d)", chunkCount, allTokens, scanned.allChunks, scanned.allTokens)
	}
	if len(scanned.chunks) == 0 {
		return &OnlineAnswerIndex{}, nil
	}
	terms := bm25QueryTerms(query)
	postings := make(map[string][]rank.BM25Posting, len(terms))
	for _, term := range terms {
		if _, ok := postings[term]; ok {
			continue
		}
		list, err := queryOnlinePostings(ctx, tx, term, scanned.cids)
		if err != nil {
			return nil, err
		}
		postings[term] = list
	}
	return &OnlineAnswerIndex{
		chunks:   scanned.chunks,
		vectors:  scanned.vectors,
		lengths:  scanned.lengths,
		totalLen: scanned.totalTokens,
		postings: postings,
	}, nil
}

func scanOnlineChunks(ctx context.Context, tx *sql.Tx, dims int, filter *snapshotFilter) (out scannedOnlineChunks, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.cid, d.id, d.path, d.digest, c.start_line, c.end_line, c.ntok, c.vec FROM chunks c JOIN docs d ON d.id = c.doc_id ORDER BY d.path, d.id, c.ordinal`)
	if err != nil {
		return scannedOnlineChunks{}, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	out = scannedOnlineChunks{cids: map[int64]int{}}
	for rows.Next() {
		var cid int64
		var docID, path, digest string
		var startLine, endLine, ntok int
		var vecBlob []byte
		if err := rows.Scan(&cid, &docID, &path, &digest, &startLine, &endLine, &ntok, &vecBlob); err != nil {
			return scannedOnlineChunks{}, err
		}
		out.allChunks++
		out.allTokens += ntok
		if filter != nil {
			if filter.reset {
				want, ok := filter.allow[docID]
				if !ok || digest != want.digest || path != want.path {
					continue
				}
			} else if filter.exclude[docID] {
				continue
			}
		}
		if len(vecBlob) != dims*4 || ntok < 0 || startLine < 1 || endLine < startLine {
			return scannedOnlineChunks{}, fmt.Errorf("online answer chunk %d invalid", cid)
		}
		out.cids[cid] = len(out.chunks)
		out.chunks = append(out.chunks, semsearch.Chunk{Path: docID + ".md", StartLine: startLine, EndLine: endLine})
		out.vectors = append(out.vectors, decodeVectorLE(vecBlob, dims))
		out.lengths = append(out.lengths, ntok)
		out.totalTokens += ntok
	}
	if err := rows.Err(); err != nil {
		return scannedOnlineChunks{}, err
	}
	return out, nil
}

func hydrateOnlineAnswers(ctx context.Context, tx *sql.Tx, ids []string, filter *snapshotFilter) (out []OnlineAnswer, err error) {
	if len(ids) == 0 {
		return nil, nil
	}
	stmt, err := tx.PrepareContext(ctx, `SELECT id, title, body FROM docs WHERE id = ?`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, stmt.Close()) }()
	out = make([]OnlineAnswer, 0, len(ids))
	for _, id := range ids {
		if filter != nil {
			if filter.reset {
				if want, ok := filter.allow[id]; ok {
					out = append(out, want.answer)
					continue
				}
			} else if ans, ok := filter.overlay[id]; ok {
				out = append(out, ans)
				continue
			}
		}
		var ans OnlineAnswer
		if err := stmt.QueryRowContext(ctx, id).Scan(&ans.ID, &ans.Title, &ans.Body); err != nil {
			return nil, fmt.Errorf("hydrate online answer %s: %w", id, err)
		}
		out = append(out, ans)
	}
	return out, nil
}

func queryOnlinePostings(ctx context.Context, tx *sql.Tx, term string, cids map[int64]int) (list []rank.BM25Posting, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT doc, count(*) FROM fts_vocab WHERE term = ? GROUP BY doc`, term)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var cid int64
		var tf int
		if err := rows.Scan(&cid, &tf); err != nil {
			return nil, err
		}
		row, ok := cids[cid]
		if !ok {
			continue
		}
		list = append(list, rank.BM25Posting{Document: row, Frequency: tf})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(list, func(a, b rank.BM25Posting) int { return cmp.Compare(a.Document, b.Document) })
	return list, nil
}

func encodeVectorLE(v []float32) []byte {
	b := make([]byte, len(v)*4)
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(x))
	}
	return b
}

func decodeVectorLE(b []byte, dims int) []float32 {
	v := make([]float32, dims)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return v
}
