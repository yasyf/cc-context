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
	dims        int
	allowed     map[string]storedOnlineDoc
	cids        map[int64]int
	index       *OnlineAnswerIndex
}

type cachedOnlineStore struct {
	path      string
	onRebuild func(path string)

	gate          chan struct{}
	closed        bool
	writer        *onlineAnswerStore
	readerDB      *sql.DB
	readerConn    *sql.Conn
	fileInfo      os.FileInfo
	storedVersion int64
	storedDocs    map[string]storedOnlineDoc
	snap          *cachedOnlineSnapshot

	rebuilds        atomic.Int64
	postingsQueries atomic.Int64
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

// SyncCapped updates the cached store in place when the delta is within maxInlineDelta (or always when negative).
func (c *OnlineAnswerCache) SyncCapped(ctx context.Context, emb Embedder, corpus OwnedAnswerCorpus, root string, chunker Chunker, model string, maxInlineDelta int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path := onlineAnswerPath(root, corpus.Filter, model, chunker, emb.Dims())
	s, err := c.storeFor(path)
	if err != nil {
		return err
	}
	return s.syncCapped(ctx, emb, corpus, chunker, maxInlineDelta)
}

// Load syncs when the delta is within maxInlineDelta (or always when negative), then returns a cached or freshly built snapshot for query.
func (c *OnlineAnswerCache) Load(ctx context.Context, emb Embedder, corpus OwnedAnswerCorpus, root string, chunker Chunker, model, query string, maxInlineDelta int) (*OnlineAnswerIndex, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := onlineAnswerPath(root, corpus.Filter, model, chunker, emb.Dims())
	s, err := c.storeFor(path)
	if err != nil {
		return nil, err
	}
	return s.load(ctx, emb, corpus, chunker, query, maxInlineDelta)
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
	s.storedDocs = nil
	s.storedVersion = 0
	s.snap = nil
	return errors.Join(errs...)
}

func (s *cachedOnlineStore) dropIfReplacedLocked() error {
	if s.writer == nil && s.readerDB == nil && s.readerConn == nil {
		return nil
	}
	info, err := s.statPath()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_ = s.closeHandlesLocked()
			return nil
		}
		return err
	}
	if s.fileInfo != nil && os.SameFile(s.fileInfo, info) {
		return nil
	}
	_ = s.closeHandlesLocked()
	return nil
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
	s.storedDocs = nil
	s.storedVersion = 0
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
			_ = w.close()
			return err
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
		s.storedDocs = nil
		s.storedVersion = 0
		s.snap = nil
	}
	return nil
}

func (s *cachedOnlineStore) syncCapped(ctx context.Context, emb Embedder, corpus OwnedAnswerCorpus, chunker Chunker, maxInlineDelta int) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := s.lock(ctx); err != nil {
		return err
	}
	if s.closed {
		s.unlock()
		return sql.ErrConnDone
	}
	if err := s.dropIfReplacedLocked(); err != nil {
		s.unlock()
		return err
	}
	if s.writer == nil {
		_, statErr := s.statPath()
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			s.unlock()
			return statErr
		}
		if errors.Is(statErr, os.ErrNotExist) {
			s.unlock()
			if len(corpus.Documents) == 0 {
				return nil
			}
			if maxInlineDelta >= 0 && len(corpus.Documents) > maxInlineDelta {
				return nil
			}
			toUpsert, _ := diffOnlineDocs(corpus.Documents, nil)
			prepared, err := prepareOnlineAnswers(ctx, emb, corpus.Source, toUpsert, chunker)
			if err != nil {
				return err
			}
			if err := s.lock(ctx); err != nil {
				return err
			}
			defer s.unlock()
			if err := s.dropIfReplacedLocked(); err != nil {
				return err
			}
			if err := s.ensureHandles(ctx); err != nil {
				return err
			}
			return s.writer.applyDelta(ctx, prepared, nil)
		}
	}

	if err := s.ensureHandles(ctx); err != nil {
		s.unlock()
		return err
	}
	toUpsert, toDelete, err := s.checkSyncLocked(ctx, corpus.Documents, maxInlineDelta)
	s.unlock()
	if err != nil || (len(toUpsert) == 0 && len(toDelete) == 0) {
		return err
	}

	prepared, err := prepareOnlineAnswers(ctx, emb, corpus.Source, toUpsert, chunker)
	if err != nil {
		return err
	}

	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.unlock()
	if err := s.dropIfReplacedLocked(); err != nil {
		return err
	}
	if err := s.ensureHandles(ctx); err != nil {
		return err
	}
	return s.writer.applyDelta(ctx, prepared, toDelete)
}

func (s *cachedOnlineStore) load(ctx context.Context, emb Embedder, corpus OwnedAnswerCorpus, chunker Chunker, query string, maxInlineDelta int) (*OnlineAnswerIndex, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dims := emb.Dims()
	allowed := allowedOnlineDocs(corpus.Documents)

	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	if s.closed {
		s.unlock()
		return nil, sql.ErrConnDone
	}
	if err := s.dropIfReplacedLocked(); err != nil {
		s.unlock()
		return nil, err
	}
	if s.writer == nil {
		_, statErr := s.statPath()
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			s.unlock()
			return nil, statErr
		}
		if errors.Is(statErr, os.ErrNotExist) {
			s.unlock()
			if len(corpus.Documents) == 0 {
				return &OnlineAnswerIndex{}, nil
			}
			if maxInlineDelta >= 0 && len(corpus.Documents) > maxInlineDelta {
				return &OnlineAnswerIndex{}, nil
			}
			toUpsert, _ := diffOnlineDocs(corpus.Documents, nil)
			prepared, err := prepareOnlineAnswers(ctx, emb, corpus.Source, toUpsert, chunker)
			if err != nil {
				return nil, err
			}
			if err := s.lock(ctx); err != nil {
				return nil, err
			}
			defer s.unlock()
			if err := s.dropIfReplacedLocked(); err != nil {
				return nil, err
			}
			if err := s.ensureHandles(ctx); err != nil {
				return nil, err
			}
			if err := s.writer.applyDelta(ctx, prepared, nil); err != nil {
				return nil, err
			}
			return s.snapshotLocked(ctx, query, dims, allowed)
		}
	}

	if err := s.ensureHandles(ctx); err != nil {
		s.unlock()
		return nil, err
	}
	idx, toUpsert, toDelete, err := s.checkSyncOrSnapshotLocked(ctx, corpus.Documents, query, dims, allowed, maxInlineDelta)
	s.unlock()
	if err != nil || idx != nil {
		return idx, err
	}

	prepared, err := prepareOnlineAnswers(ctx, emb, corpus.Source, toUpsert, chunker)
	if err != nil {
		return nil, err
	}

	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer s.unlock()
	if err := s.dropIfReplacedLocked(); err != nil {
		return nil, err
	}
	if err := s.ensureHandles(ctx); err != nil {
		return nil, err
	}
	if err := s.writer.applyDelta(ctx, prepared, toDelete); err != nil {
		return nil, err
	}
	return s.snapshotLocked(ctx, query, dims, allowed)
}

func (s *cachedOnlineStore) checkSyncLocked(ctx context.Context, docs []OwnedAnswerDocument, maxInlineDelta int) ([]upsertOnlineDoc, []deleteOnlineDoc, error) {
	reset := false
	defer func() {
		if reset {
			s.resetReader()
		}
	}()
	tx, err := s.readerConn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		reset = true
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := s.refreshStoredDocsLocked(ctx, tx); err != nil {
		reset = true
		return nil, nil, err
	}

	toUpsert, toDelete := diffOnlineDocs(docs, s.storedDocs)
	delta := len(toUpsert) + len(toDelete)
	if delta == 0 || (maxInlineDelta >= 0 && delta > maxInlineDelta) {
		return nil, nil, nil
	}
	return toUpsert, toDelete, nil
}

func (s *cachedOnlineStore) checkSyncOrSnapshotLocked(ctx context.Context, docs []OwnedAnswerDocument, query string, dims int, allowed map[string]storedOnlineDoc, maxInlineDelta int) (*OnlineAnswerIndex, []upsertOnlineDoc, []deleteOnlineDoc, error) {
	reset := false
	defer func() {
		if reset {
			s.resetReader()
		}
	}()
	tx, err := s.readerConn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		reset = true
		return nil, nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	ver, err := s.refreshStoredDocsLocked(ctx, tx)
	if err != nil {
		reset = true
		return nil, nil, nil, err
	}

	toUpsert, toDelete := diffOnlineDocs(docs, s.storedDocs)
	delta := len(toUpsert) + len(toDelete)
	if delta > 0 && (maxInlineDelta < 0 || delta <= maxInlineDelta) {
		return nil, toUpsert, toDelete, nil
	}
	idx, err := s.snapshotInTxLocked(ctx, tx, ver, query, dims, allowed)
	if err != nil {
		reset = true
		return nil, nil, nil, err
	}
	return idx, nil, nil, nil
}

func (s *cachedOnlineStore) snapshotLocked(ctx context.Context, query string, dims int, allowed map[string]storedOnlineDoc) (*OnlineAnswerIndex, error) {
	reset := false
	defer func() {
		if reset {
			s.resetReader()
		}
	}()
	tx, err := s.readerConn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		reset = true
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	ver, err := s.refreshStoredDocsLocked(ctx, tx)
	if err != nil {
		reset = true
		return nil, err
	}
	idx, err := s.snapshotInTxLocked(ctx, tx, ver, query, dims, allowed)
	if err != nil {
		reset = true
		return nil, err
	}
	return idx, nil
}

func (s *cachedOnlineStore) refreshStoredDocsLocked(ctx context.Context, tx *sql.Tx) (int64, error) {
	var ver int64
	if err := tx.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&ver); err != nil {
		return 0, err
	}
	if s.storedDocs == nil || s.storedVersion != ver {
		stored, err := readOnlineDocsTx(ctx, tx)
		if err != nil {
			return 0, err
		}
		s.storedDocs = stored
		s.storedVersion = ver
	}
	return ver, nil
}

func (s *cachedOnlineStore) snapshotInTxLocked(ctx context.Context, tx *sql.Tx, ver int64, query string, dims int, allowed map[string]storedOnlineDoc) (*OnlineAnswerIndex, error) {
	terms := bm25QueryTerms(query)
	if s.snap != nil && s.snap.dataVersion == ver && s.snap.dims == dims && maps.Equal(s.snap.allowed, allowed) {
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
	scanned, err := scanOnlineChunks(ctx, tx, dims, allowed)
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
			dims:        dims,
			allowed:     allowed,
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
		postings: postings,
	}
	s.snap = &cachedOnlineSnapshot{
		dataVersion: ver,
		dims:        dims,
		allowed:     allowed,
		cids:        scanned.cids,
		index:       idx,
	}
	go idx.buildDenseCodes()
	return idx, nil
}
