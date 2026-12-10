package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

// OnlineAnswerCache keeps SQLite handles and ranking snapshots warm per store path within one process.
type OnlineAnswerCache struct {
	mu        sync.Mutex
	closed    bool
	stores    map[string]*cachedOnlineStore
	onRebuild func(path string)
}

type cachedOnlineSnapshot struct {
	dataVersion int64
	rev         int64
	dims        int
	filter      *snapshotFilter
	cids        map[int64]int
	index       *OnlineAnswerIndex
}

type feedSyncPlan struct {
	toEmbed     []AnswerChange
	metaUpdates []AnswerChange
	rekeys      []rekeyOnlineDoc
	toDelete    []string
	filter      *snapshotFilter
}

type deferredAnswerSync struct {
	rev     int64
	next    AnswerFeedCursor
	changes []AnswerChange
	reset   bool
	plan    feedSyncPlan
}

type cachedOnlineStore struct {
	path      string
	onRebuild func(path string)

	gate       chan struct{}
	closed     bool
	writer     *onlineAnswerStore
	readerDB   *sql.DB
	readerConn *sql.Conn
	fileInfo   os.FileInfo
	snap       *cachedOnlineSnapshot
	deferred   *deferredAnswerSync

	rebuilds        atomic.Int64
	postingsQueries atomic.Int64
	fullDocDiffs    atomic.Int64
}

// NewOnlineAnswerCache creates an empty process-scoped online answer snapshot cache.
func NewOnlineAnswerCache() *OnlineAnswerCache {
	return &OnlineAnswerCache{stores: map[string]*cachedOnlineStore{}}
}

// Close releases all cached SQLite handles and snapshots.
func (c *OnlineAnswerCache) Close() error {
	c.mu.Lock()
	c.closed = true
	stores := make([]*cachedOnlineStore, 0, len(c.stores))
	for _, s := range c.stores {
		stores = append(stores, s)
	}
	clear(c.stores)
	c.mu.Unlock()

	errs := make([]error, 0, len(stores))
	for _, s := range stores {
		errs = append(errs, s.close())
	}
	return errors.Join(errs...)
}

// SyncCapped updates the cached store in place when embeds stay within maxInlineDelta (or always when negative).
func (c *OnlineAnswerCache) SyncCapped(ctx context.Context, emb Embedder, feed OnlineAnswerFeed, root string, chunker Chunker, model string, maxInlineDelta int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path := onlineAnswerPath(root, feed.Filter, model, chunker, emb.Dims())
	s, err := c.storeFor(path)
	if err != nil {
		return err
	}
	return s.syncCapped(ctx, emb, feed, chunker, maxInlineDelta)
}

// Load syncs from feed when embeds stay within maxInlineDelta (or always when negative), then returns a cached or freshly built snapshot for query.
func (c *OnlineAnswerCache) Load(ctx context.Context, emb Embedder, feed OnlineAnswerFeed, root string, chunker Chunker, model, query string, maxInlineDelta int) (*OnlineAnswerIndex, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := onlineAnswerPath(root, feed.Filter, model, chunker, emb.Dims())
	s, err := c.storeFor(path)
	if err != nil {
		return nil, err
	}
	return s.load(ctx, emb, feed, chunker, query, maxInlineDelta)
}

func (c *OnlineAnswerCache) storeFor(path string) (*cachedOnlineStore, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, sql.ErrConnDone
	}
	s, ok := c.stores[abs]
	if !ok {
		s = &cachedOnlineStore{path: abs, onRebuild: c.onRebuild, gate: make(chan struct{}, 1)}
		c.stores[abs] = s
	}
	return s, nil
}

func (s *cachedOnlineStore) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *cachedOnlineStore) unlock() {
	<-s.gate
}

func (s *cachedOnlineStore) statPath() (os.FileInfo, error) {
	return os.Stat(s.path) // #nosec G703 -- fixed SQLite file in the configured cache's SHA-256 namespace
}

func (s *cachedOnlineStore) closeHandlesLocked() error {
	var errs []error
	if s.readerConn != nil {
		errs = append(errs, s.readerConn.Close())
		s.readerConn = nil
	}
	if s.readerDB != nil {
		errs = append(errs, s.readerDB.Close())
		s.readerDB = nil
	}
	if s.writer != nil {
		errs = append(errs, s.writer.close())
		s.writer = nil
	}
	s.fileInfo = nil
	s.snap = nil
	s.deferred = nil
	return errors.Join(errs...)
}

func (s *cachedOnlineStore) dropIfReplacedLocked() error {
	if s.writer == nil && s.readerDB == nil && s.readerConn == nil {
		return nil
	}
	info, err := s.statPath()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s.closeHandlesLocked()
		}
		return err
	}
	if s.fileInfo != nil && os.SameFile(s.fileInfo, info) {
		return nil
	}
	return s.closeHandlesLocked()
}

func (s *cachedOnlineStore) close() error {
	s.gate <- struct{}{}
	defer s.unlock()
	s.closed = true
	return s.closeHandlesLocked()
}

func (s *cachedOnlineStore) resetReader() {
	if s.readerConn != nil {
		_ = s.readerConn.Close()
		s.readerConn = nil
	}
	s.snap = nil
}

func (s *cachedOnlineStore) ensureHandles(ctx context.Context) error {
	if s.closed {
		return sql.ErrConnDone
	}
	if s.writer == nil {
		w, err := openOnlineAnswers(ctx, s.path)
		if err != nil {
			return err
		}
		info, err := s.statPath()
		if err != nil {
			return errors.Join(err, w.close())
		}
		s.writer = w
		s.fileInfo = info
	}
	if s.readerDB == nil {
		dsn, err := onlineAnswerReaderDSN(s.path)
		if err != nil {
			return err
		}
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			return err
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		db.SetConnMaxIdleTime(0)
		db.SetConnMaxLifetime(0)
		s.readerDB = db
	}
	if s.readerConn == nil {
		conn, err := s.readerDB.Conn(ctx)
		if err != nil {
			return err
		}
		s.readerConn = conn
		s.snap = nil
	}
	return nil
}

func (s *cachedOnlineStore) syncCapped(ctx context.Context, emb Embedder, feed OnlineAnswerFeed, chunker Chunker, maxInlineDelta int) error {
	_, err := s.syncAndLoad(ctx, emb, feed, chunker, "", maxInlineDelta, false)
	return err
}

func (s *cachedOnlineStore) load(ctx context.Context, emb Embedder, feed OnlineAnswerFeed, chunker Chunker, query string, maxInlineDelta int) (*OnlineAnswerIndex, error) {
	return s.syncAndLoad(ctx, emb, feed, chunker, query, maxInlineDelta, true)
}

func mergeDeferredChanges(base, delta []AnswerChange, reset bool) []AnswerChange {
	combined := make([]AnswerChange, 0, len(base)+len(delta))
	combined = append(combined, base...)
	combined = append(combined, delta...)
	if reset {
		return filterMemberChanges(combined)
	}
	return dedupeChanges(combined)
}

func (s *cachedOnlineStore) syncAndLoad(ctx context.Context, emb Embedder, feed OnlineAnswerFeed, chunker Chunker, query string, maxInlineDelta int, wantSnapshot bool) (*OnlineAnswerIndex, error) {
	dims := emb.Dims()
	coldReset := feed.ColdReset
	const maxAttempts = 4

	for attempt := range maxAttempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lastAttempt := attempt+1 == maxAttempts

		exists, observed, deferred, err := s.observeState(ctx)
		if err != nil {
			return nil, err
		}

		var (
			changes []AnswerChange
			next    AnswerFeedCursor
			reset   bool
			reuse   *feedSyncPlan
		)
		if !exists && coldReset != nil {
			changes, next, reset = coldReset.Changes, coldReset.Next, true
			coldReset = nil
		} else {
			if exists {
				coldReset = nil
			}
			since := observed.cursor
			if deferred != nil {
				since = deferred.next
			}
			changes, next, reset, err = feed.Source.AnswerChanges(ctx, since)
			if err != nil {
				return nil, err
			}
			if deferred != nil && !reset {
				if len(changes) == 0 {
					changes = deferred.changes
					reuse = &deferred.plan
				} else {
					changes = mergeDeferredChanges(deferred.changes, changes, deferred.reset)
				}
				reset = deferred.reset
			}
		}

		if !exists {
			members := filterMemberChanges(changes)
			if len(members) == 0 || (maxInlineDelta >= 0 && len(members) > maxInlineDelta) {
				if !wantSnapshot {
					return nil, nil
				}
				return &OnlineAnswerIndex{}, nil
			}
			prepared, err := prepareFeedAnswers(ctx, emb, members, chunker)
			if err != nil {
				return nil, err
			}
			idx, retry, err := s.applyColdAndSnapshot(ctx, next, prepared, query, dims, wantSnapshot)
			if err != nil {
				return nil, err
			}
			if retry {
				coldReset = nil
				continue
			}
			return idx, nil
		}

		if !reset && len(changes) == 0 {
			idx, retry, err := s.finishCaughtUp(ctx, observed, next, query, dims, wantSnapshot)
			if err != nil {
				return nil, err
			}
			if retry {
				continue
			}
			return idx, nil
		}

		plan, idx, retry, err := s.planChanges(ctx, observed, changes, next, reset, query, dims, maxInlineDelta, wantSnapshot, lastAttempt, reuse)
		if err != nil {
			return nil, err
		}
		if retry {
			continue
		}
		if plan == nil {
			return idx, nil
		}

		prepared, err := prepareFeedAnswers(ctx, emb, plan.toEmbed, chunker)
		if err != nil {
			return nil, err
		}
		idx, retry, err = s.applyPlanAndSnapshot(ctx, observed.rev, next, plan, prepared, query, dims, wantSnapshot, lastAttempt)
		if err != nil {
			return nil, err
		}
		if retry {
			continue
		}
		return idx, nil
	}
	return nil, errStoreRevCASLost
}

func (s *cachedOnlineStore) observeState(ctx context.Context) (bool, onlineStoreState, *deferredAnswerSync, error) {
	if err := s.lock(ctx); err != nil {
		return false, onlineStoreState{}, nil, err
	}
	defer s.unlock()
	if s.closed {
		return false, onlineStoreState{}, nil, sql.ErrConnDone
	}
	if err := s.dropIfReplacedLocked(); err != nil {
		return false, onlineStoreState{}, nil, err
	}
	if s.writer == nil {
		_, statErr := s.statPath()
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return false, onlineStoreState{}, nil, statErr
		}
		if errors.Is(statErr, os.ErrNotExist) {
			return false, onlineStoreState{}, nil, nil
		}
	}
	if err := s.ensureHandles(ctx); err != nil {
		return false, onlineStoreState{}, nil, err
	}
	state, err := s.readStateLocked(ctx)
	if err != nil {
		return false, onlineStoreState{}, nil, err
	}
	if s.deferred != nil && s.deferred.rev != state.rev {
		s.deferred = nil
	}
	return true, state, s.deferred, nil
}

func (s *cachedOnlineStore) applyColdAndSnapshot(ctx context.Context, next AnswerFeedCursor, prepared []preparedOnlineDoc, query string, dims int, wantSnapshot bool) (*OnlineAnswerIndex, bool, error) {
	if err := s.lock(ctx); err != nil {
		return nil, false, err
	}
	defer s.unlock()
	if s.closed {
		return nil, false, sql.ErrConnDone
	}
	if err := s.dropIfReplacedLocked(); err != nil {
		return nil, false, err
	}
	if err := s.ensureHandles(ctx); err != nil {
		return nil, false, err
	}
	newRev, err := s.writer.applyFeedUpdate(ctx, 0, next, nil, nil, prepared, nil)
	if errors.Is(err, errStoreRevCASLost) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !wantSnapshot {
		return nil, false, nil
	}
	return s.verifiedSnapshotLocked(ctx, newRev, query, dims, nil, false)
}

func (s *cachedOnlineStore) finishCaughtUp(ctx context.Context, observed onlineStoreState, next AnswerFeedCursor, query string, dims int, wantSnapshot bool) (*OnlineAnswerIndex, bool, error) {
	if err := s.lock(ctx); err != nil {
		return nil, false, err
	}
	defer s.unlock()
	if s.closed {
		return nil, false, sql.ErrConnDone
	}
	if err := s.dropIfReplacedLocked(); err != nil {
		return nil, false, err
	}
	if s.writer == nil {
		return nil, true, nil
	}
	if err := s.ensureHandles(ctx); err != nil {
		return nil, false, err
	}
	syncedRev := observed.rev
	cursorUnchanged := (observed.hasCursor && observed.cursor == next) || (!observed.hasCursor && next.Epoch == "")
	if !cursorUnchanged {
		newRev, err := s.writer.applyFeedUpdate(ctx, observed.rev, next, nil, nil, nil, nil)
		if errors.Is(err, errStoreRevCASLost) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		syncedRev = newRev
	}
	if !wantSnapshot {
		return nil, false, nil
	}
	return s.verifiedSnapshotLocked(ctx, syncedRev, query, dims, nil, false)
}

func (s *cachedOnlineStore) planChanges(
	ctx context.Context,
	observed onlineStoreState,
	changes []AnswerChange,
	next AnswerFeedCursor,
	reset bool,
	query string,
	dims int,
	maxInlineDelta int,
	wantSnapshot bool,
	lastAttempt bool,
	reuse *feedSyncPlan,
) (plan *feedSyncPlan, idx *OnlineAnswerIndex, retry bool, err error) {
	if err := s.lock(ctx); err != nil {
		return nil, nil, false, err
	}
	defer s.unlock()
	if s.closed {
		return nil, nil, false, sql.ErrConnDone
	}
	if err := s.dropIfReplacedLocked(); err != nil {
		return nil, nil, false, err
	}
	if s.writer == nil {
		return nil, nil, true, nil
	}
	if err := s.ensureHandles(ctx); err != nil {
		return nil, nil, false, err
	}

	resetReader := false
	defer func() {
		if resetReader {
			s.resetReader()
		}
	}()
	tx, err := s.readerConn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		resetReader = true
		return nil, nil, false, err
	}
	defer func() {
		if rbErr := rollbackReadTx(tx); rbErr != nil {
			resetReader = true
			plan = nil
			idx = nil
			retry = false
			err = errors.Join(err, rbErr)
		}
	}()

	txState, ver, err := readOnlineStoreStateWithVersion(ctx, tx)
	if err != nil {
		resetReader = true
		return nil, nil, false, err
	}
	if txState.rev != observed.rev {
		if !lastAttempt {
			return nil, nil, true, nil
		}
		if !reset {
			return nil, nil, false, errStoreRevCASLost
		}
	}

	var p feedSyncPlan
	if reuse != nil && txState.rev == observed.rev {
		p = *reuse
	} else if reset {
		s.fullDocDiffs.Add(1)
		stored, err := readOnlineDocsTx(ctx, tx)
		if err != nil {
			resetReader = true
			return nil, nil, false, err
		}
		p.toEmbed, p.metaUpdates, p.rekeys, p.toDelete, p.filter = diffResetChanges(changes, stored)
	} else {
		deduped := dedupeChanges(changes)
		ids := make([]string, len(deduped))
		for i, c := range deduped {
			ids[i] = c.ID
		}
		existing, err := readOnlineDocsByIDsTx(ctx, tx, ids)
		if err != nil {
			resetReader = true
			return nil, nil, false, err
		}
		p.toEmbed, p.metaUpdates, p.toDelete, p.filter = diffDeltaChanges(deduped, existing)
	}

	if txState.rev != observed.rev {
		if !wantSnapshot {
			return nil, nil, false, nil
		}
		idx, err = s.snapshotInTxLocked(ctx, tx, ver, txState.rev, query, dims, p.filter)
		if err != nil {
			resetReader = true
			return nil, nil, false, err
		}
		return nil, idx, false, nil
	}

	if maxInlineDelta >= 0 && len(p.toEmbed) > maxInlineDelta {
		s.deferred = &deferredAnswerSync{rev: observed.rev, next: next, changes: changes, reset: reset, plan: p}
		if !wantSnapshot {
			return nil, nil, false, nil
		}
		idx, err = s.snapshotInTxLocked(ctx, tx, ver, txState.rev, query, dims, p.filter)
		if err != nil {
			resetReader = true
			return nil, nil, false, err
		}
		return nil, idx, false, nil
	}

	if len(p.toEmbed) == 0 && len(p.metaUpdates) == 0 && len(p.rekeys) == 0 && len(p.toDelete) == 0 {
		cursorUnchanged := (observed.hasCursor && observed.cursor == next) || (!observed.hasCursor && next.Epoch == "")
		if cursorUnchanged {
			s.deferred = nil
			if !wantSnapshot {
				return nil, nil, false, nil
			}
			idx, err = s.snapshotInTxLocked(ctx, tx, ver, txState.rev, query, dims, nil)
			if err != nil {
				resetReader = true
				return nil, nil, false, err
			}
			return nil, idx, false, nil
		}
	}

	return &p, nil, false, nil
}

func (s *cachedOnlineStore) applyPlanAndSnapshot(
	ctx context.Context,
	observedRev int64,
	next AnswerFeedCursor,
	plan *feedSyncPlan,
	prepared []preparedOnlineDoc,
	query string,
	dims int,
	wantSnapshot bool,
	lastAttempt bool,
) (*OnlineAnswerIndex, bool, error) {
	if err := s.lock(ctx); err != nil {
		return nil, false, err
	}
	defer s.unlock()
	if s.closed {
		return nil, false, sql.ErrConnDone
	}
	if err := s.dropIfReplacedLocked(); err != nil {
		return nil, false, err
	}
	if s.writer == nil {
		return nil, true, nil
	}
	if err := s.ensureHandles(ctx); err != nil {
		return nil, false, err
	}
	newRev, err := s.writer.applyFeedUpdate(ctx, observedRev, next, plan.toDelete, plan.rekeys, prepared, plan.metaUpdates)
	if errors.Is(err, errStoreRevCASLost) {
		if !lastAttempt {
			return nil, true, nil
		}
		if !wantSnapshot {
			return nil, false, nil
		}
		if plan.filter != nil && plan.filter.reset && len(plan.rekeys) == 0 {
			idx, _, snapErr := s.verifiedSnapshotLocked(ctx, observedRev, query, dims, plan.filter, true)
			return idx, false, snapErr
		}
		return nil, false, errStoreRevCASLost
	}
	if err != nil {
		return nil, false, err
	}
	s.deferred = nil
	if !wantSnapshot {
		return nil, false, nil
	}
	idx, retry, err := s.verifiedSnapshotLocked(ctx, newRev, query, dims, nil, false)
	if retry && lastAttempt && plan.filter != nil && plan.filter.reset && len(plan.rekeys) == 0 {
		idx, _, snapErr := s.verifiedSnapshotLocked(ctx, newRev, query, dims, plan.filter, true)
		return idx, false, snapErr
	}
	return idx, retry, err
}

func (s *cachedOnlineStore) readStateLocked(ctx context.Context) (state onlineStoreState, err error) {
	resetReader := false
	defer func() {
		if resetReader {
			s.resetReader()
		}
	}()
	tx, err := s.readerConn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		resetReader = true
		return onlineStoreState{}, err
	}
	defer func() {
		if rbErr := rollbackReadTx(tx); rbErr != nil {
			resetReader = true
			state = onlineStoreState{}
			err = errors.Join(err, rbErr)
		}
	}()
	state, err = readOnlineStoreState(ctx, tx)
	if err != nil {
		resetReader = true
		return onlineStoreState{}, err
	}
	return state, nil
}

func readOnlineStoreStateWithVersion(ctx context.Context, tx *sql.Tx) (onlineStoreState, int64, error) {
	state, err := readOnlineStoreState(ctx, tx)
	if err != nil {
		return onlineStoreState{}, 0, err
	}
	var ver int64
	if err := tx.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&ver); err != nil {
		return onlineStoreState{}, 0, err
	}
	return state, ver, nil
}

func (s *cachedOnlineStore) verifiedSnapshotLocked(
	ctx context.Context,
	expectedRev int64,
	query string,
	dims int,
	filter *snapshotFilter,
	allowRevMismatch bool,
) (idx *OnlineAnswerIndex, retry bool, err error) {
	resetReader := false
	defer func() {
		if resetReader {
			s.resetReader()
		}
	}()
	tx, err := s.readerConn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		resetReader = true
		return nil, false, err
	}
	defer func() {
		if rbErr := rollbackReadTx(tx); rbErr != nil {
			resetReader = true
			idx = nil
			retry = false
			err = errors.Join(err, rbErr)
		}
	}()
	txState, ver, err := readOnlineStoreStateWithVersion(ctx, tx)
	if err != nil {
		resetReader = true
		return nil, false, err
	}
	if txState.rev != expectedRev && !allowRevMismatch {
		return nil, true, nil
	}
	idx, err = s.snapshotInTxLocked(ctx, tx, ver, txState.rev, query, dims, filter)
	if err != nil {
		resetReader = true
		return nil, false, err
	}
	return idx, false, nil
}

func snapshotFiltersEqual(a, b *snapshotFilter) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil {
		return !b.reset && len(b.exclude) == 0 && len(b.overlay) == 0
	}
	if b == nil {
		return !a.reset && len(a.exclude) == 0 && len(a.overlay) == 0
	}
	return a.reset == b.reset &&
		maps.Equal(a.exclude, b.exclude) &&
		maps.Equal(a.allow, b.allow) &&
		maps.Equal(a.overlay, b.overlay)
}

func (s *cachedOnlineStore) snapshotInTxLocked(ctx context.Context, tx *sql.Tx, ver, rev int64, query string, dims int, filter *snapshotFilter) (*OnlineAnswerIndex, error) {
	terms := bm25QueryTerms(query)
	if s.snap != nil && s.snap.dataVersion == ver && s.snap.rev == rev && s.snap.dims == dims && snapshotFiltersEqual(s.snap.filter, filter) {
		if len(s.snap.index.chunks) == 0 {
			return s.snap.index, nil
		}
		missing := s.snap.index.missingPostings(terms)
		if len(missing) > 0 {
			loaded := make(map[string][]rank.BM25Posting, len(missing))
			for _, term := range missing {
				list, err := queryOnlinePostings(ctx, tx, term, s.snap.cids)
				if err != nil {
					return nil, err
				}
				s.postingsQueries.Add(1)
				loaded[term] = list
			}
			s.snap.index.mergePostings(loaded)
		}
		return s.snap.index, nil
	}

	if s.onRebuild != nil {
		s.onRebuild(s.path)
	}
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
	s.rebuilds.Add(1)
	if len(scanned.chunks) == 0 {
		idx := &OnlineAnswerIndex{postings: map[string][]rank.BM25Posting{}}
		s.snap = &cachedOnlineSnapshot{
			dataVersion: ver,
			rev:         rev,
			dims:        dims,
			filter:      filter,
			cids:        scanned.cids,
			index:       idx,
		}
		return idx, nil
	}
	postings := make(map[string][]rank.BM25Posting, len(terms))
	for _, term := range terms {
		if _, ok := postings[term]; ok {
			continue
		}
		list, err := queryOnlinePostings(ctx, tx, term, scanned.cids)
		if err != nil {
			return nil, err
		}
		s.postingsQueries.Add(1)
		postings[term] = list
	}
	idx := &OnlineAnswerIndex{
		chunks:   scanned.chunks,
		vectors:  scanned.vectors,
		lengths:  scanned.lengths,
		totalLen: scanned.totalTokens,
		answers:  scanned.answers,
		postings: postings,
	}
	s.snap = &cachedOnlineSnapshot{
		dataVersion: ver,
		rev:         rev,
		dims:        dims,
		filter:      filter,
		cids:        scanned.cids,
		index:       idx,
	}
	go idx.buildDenseCodes()
	return idx, nil
}
