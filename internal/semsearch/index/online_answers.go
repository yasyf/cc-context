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

	_ "modernc.org/sqlite" // Registers the SQLite driver with database/sql.

	"github.com/yasyf/cc-context/internal/semsearch"
	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

const onlineAnswerFormat = 1

var onlineAnswerSchema = []string{
	`CREATE TABLE IF NOT EXISTS docs(id TEXT PRIMARY KEY, path TEXT NOT NULL, digest TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS chunks(cid INTEGER PRIMARY KEY, doc_id TEXT NOT NULL, ordinal INTEGER NOT NULL, start_line INTEGER NOT NULL, end_line INTEGER NOT NULL, ntok INTEGER NOT NULL, vec BLOB NOT NULL)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS chunks_doc_ordinal ON chunks(doc_id, ordinal)`,
	`CREATE TABLE IF NOT EXISTS corpus_stats(id INTEGER PRIMARY KEY CHECK (id = 1), chunk_count INTEGER NOT NULL, total_tokens INTEGER NOT NULL)`,
	`INSERT OR IGNORE INTO corpus_stats(id, chunk_count, total_tokens) VALUES (1, 0, 0)`,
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
	denseDims  int
	denseCode  []int8
	denseSc    []float32
	denseErr   []float32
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

type onlineAnswerStore struct {
	db *sql.DB
}

type storedOnlineDoc struct {
	path   string
	digest string
}

type observedOnlineDoc struct {
	existed bool
	path    string
	digest  string
}

type upsertOnlineDoc struct {
	doc      OwnedAnswerDocument
	observed observedOnlineDoc
}

type deleteOnlineDoc struct {
	id     string
	path   string
	digest string
}

type preparedOnlineChunk struct {
	startLine int
	endLine   int
	ntok      int
	ftsBody   string
	vec       []byte
}

type preparedOnlineDoc struct {
	doc      OwnedAnswerDocument
	observed observedOnlineDoc
	chunks   []preparedOnlineChunk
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

// SyncOnlineAnswers updates the online answer SQLite store in place to match corpus.
func SyncOnlineAnswers(ctx context.Context, emb Embedder, corpus OwnedAnswerCorpus, root string, chunker Chunker, model string) error {
	return SyncOnlineAnswersCapped(ctx, emb, corpus, root, chunker, model, -1)
}

// SyncOnlineAnswersCapped updates the online answer SQLite store in place when the delta is within maxInlineDelta (or always when negative).
func SyncOnlineAnswersCapped(ctx context.Context, emb Embedder, corpus OwnedAnswerCorpus, root string, chunker Chunker, model string, maxInlineDelta int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path := onlineAnswerPath(root, corpus.Filter, model, chunker, emb.Dims())
	store, err := openAndSyncOnlineAnswers(ctx, emb, corpus, path, chunker, maxInlineDelta)
	if err != nil || store == nil {
		return err
	}
	return store.close()
}

// LoadOnlineAnswers syncs when the delta is within maxInlineDelta (or always when negative), then loads a ranking snapshot for query.
func LoadOnlineAnswers(ctx context.Context, emb Embedder, corpus OwnedAnswerCorpus, root string, chunker Chunker, model, query string, maxInlineDelta int) (idx *OnlineAnswerIndex, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := onlineAnswerPath(root, corpus.Filter, model, chunker, emb.Dims())
	store, err := openAndSyncOnlineAnswers(ctx, emb, corpus, path, chunker, maxInlineDelta)
	if err != nil {
		return nil, err
	}
	if store == nil {
		return &OnlineAnswerIndex{}, nil
	}
	defer func() { err = errors.Join(err, store.close()) }()
	return store.snapshot(ctx, query, emb.Dims(), allowedOnlineDocs(corpus.Documents))
}

func allowedOnlineDocs(docs []OwnedAnswerDocument) map[string]storedOnlineDoc {
	allowed := make(map[string]storedOnlineDoc, len(docs))
	for _, doc := range docs {
		allowed[doc.ID] = storedOnlineDoc{path: doc.Path, digest: doc.TextDigest}
	}
	return allowed
}

func openAndSyncOnlineAnswers(ctx context.Context, emb Embedder, corpus OwnedAnswerCorpus, path string, chunker Chunker, maxInlineDelta int) (*onlineAnswerStore, error) {
	_, statErr := os.Stat(path) // #nosec G703 -- fixed SQLite file in the configured cache's SHA-256 namespace
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	if errors.Is(statErr, os.ErrNotExist) {
		if len(corpus.Documents) == 0 {
			return nil, nil
		}
		if maxInlineDelta >= 0 && len(corpus.Documents) > maxInlineDelta {
			return nil, nil
		}
		toUpsert, _ := diffOnlineDocs(corpus.Documents, nil)
		prepared, err := prepareOnlineAnswers(ctx, emb, corpus.Source, toUpsert, chunker)
		if err != nil {
			return nil, err
		}
		store, err := openOnlineAnswers(ctx, path)
		if err != nil {
			return nil, err
		}
		if err := store.applyDelta(ctx, prepared, nil); err != nil {
			return nil, errors.Join(err, store.close())
		}
		return store, nil
	}
	store, err := openOnlineAnswers(ctx, path)
	if err != nil {
		return nil, err
	}
	stored, err := store.readDocs(ctx)
	if err != nil {
		return nil, errors.Join(err, store.close())
	}
	toUpsert, toDelete := diffOnlineDocs(corpus.Documents, stored)
	delta := len(toUpsert) + len(toDelete)
	if delta == 0 {
		return store, nil
	}
	if maxInlineDelta >= 0 && delta > maxInlineDelta {
		return store, nil
	}
	prepared, err := prepareOnlineAnswers(ctx, emb, corpus.Source, toUpsert, chunker)
	if err != nil {
		return nil, errors.Join(err, store.close())
	}
	if err := store.applyDelta(ctx, prepared, toDelete); err != nil {
		return nil, errors.Join(err, store.close())
	}
	return store, nil
}

func openOnlineAnswers(ctx context.Context, path string) (*onlineAnswerStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil { // #nosec G703 -- fixed ccx directory under the configured cache root
		return nil, fmt.Errorf("create online answer cache: %w", err)
	}
	if err := createOnlineAnswers(ctx, path); err != nil {
		return nil, err
	}
	return connectOnlineAnswers(path)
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

func (s *onlineAnswerStore) readDocs(ctx context.Context) (map[string]storedOnlineDoc, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, path, digest FROM docs`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanOnlineDocs(rows)
}

func readOnlineDocsTx(ctx context.Context, tx *sql.Tx) (map[string]storedOnlineDoc, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, path, digest FROM docs`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanOnlineDocs(rows)
}

func scanOnlineDocs(rows *sql.Rows) (map[string]storedOnlineDoc, error) {
	docs := map[string]storedOnlineDoc{}
	for rows.Next() {
		var id, path, digest string
		if err := rows.Scan(&id, &path, &digest); err != nil {
			return nil, err
		}
		docs[id] = storedOnlineDoc{path: path, digest: digest}
	}
	return docs, rows.Err()
}

func diffOnlineDocs(docs []OwnedAnswerDocument, stored map[string]storedOnlineDoc) ([]upsertOnlineDoc, []deleteOnlineDoc) {
	desired := make(map[string]struct{}, len(docs))
	var toUpsert []upsertOnlineDoc
	for _, doc := range docs {
		desired[doc.ID] = struct{}{}
		cur, ok := stored[doc.ID]
		if !ok || cur.digest != doc.TextDigest || cur.path != doc.Path {
			toUpsert = append(toUpsert, upsertOnlineDoc{
				doc:      doc,
				observed: observedOnlineDoc{existed: ok, path: cur.path, digest: cur.digest},
			})
		}
	}
	var toDelete []deleteOnlineDoc
	for id, cur := range stored {
		if _, ok := desired[id]; !ok {
			toDelete = append(toDelete, deleteOnlineDoc{id: id, path: cur.path, digest: cur.digest})
		}
	}
	slices.SortFunc(toDelete, func(a, b deleteOnlineDoc) int {
		return strings.Compare(a.id, b.id)
	})
	return toUpsert, toDelete
}

func prepareOnlineAnswers(ctx context.Context, emb Embedder, source OwnedAnswerText, docs []upsertOnlineDoc, chunker Chunker) ([]preparedOnlineDoc, error) {
	if len(docs) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(docs)
	slices.SortFunc(sorted, func(a, b upsertOnlineDoc) int {
		return strings.Compare(a.doc.Path, b.doc.Path)
	})
	raw := make([][]semsearch.Chunk, len(sorted))
	var texts []string
	for i, item := range sorted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunks, err := chunkOwnedAnswer(ctx, source, item.doc, chunker)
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
		prepared[i] = preparedOnlineDoc{doc: item.doc, observed: item.observed, chunks: chunks}
	}
	return prepared, nil
}

func (s *onlineAnswerStore) applyDelta(ctx context.Context, upserts []preparedOnlineDoc, deletes []deleteOnlineDoc) error {
	return s.write(ctx, func(conn *sql.Conn) error {
		stmts := make([]*sql.Stmt, 0, 8)
		defer func() {
			for _, st := range stmts {
				_ = st.Close()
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
		getDoc, err := prep(`SELECT path, digest FROM docs WHERE id = ?`)
		if err != nil {
			return err
		}
		chunkStats, err := prep(`SELECT count(*), coalesce(sum(ntok), 0) FROM chunks WHERE doc_id = ?`)
		if err != nil {
			return err
		}
		delFTS, err := prep(`DELETE FROM fts WHERE rowid IN (SELECT cid FROM chunks WHERE doc_id = ?)`)
		if err != nil {
			return err
		}
		delChunks, err := prep(`DELETE FROM chunks WHERE doc_id = ?`)
		if err != nil {
			return err
		}
		delDoc, err := prep(`DELETE FROM docs WHERE id = ?`)
		if err != nil {
			return err
		}
		upsertDoc, err := prep(`INSERT INTO docs(id, path, digest) VALUES(?, ?, ?) ON CONFLICT(id) DO UPDATE SET path = excluded.path, digest = excluded.digest`)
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

		var deltaChunks, deltaTokens int64
		for _, p := range upserts {
			var curPath, curDigest string
			err := getDoc.QueryRowContext(ctx, p.doc.ID).Scan(&curPath, &curDigest)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				if p.observed.existed {
					continue
				}
			case err != nil:
				return err
			default:
				if !p.observed.existed || curPath != p.observed.path || curDigest != p.observed.digest {
					continue
				}
				var oldCount, oldTokens int64
				if err := chunkStats.QueryRowContext(ctx, p.doc.ID).Scan(&oldCount, &oldTokens); err != nil {
					return err
				}
				deltaChunks -= oldCount
				deltaTokens -= oldTokens
				if _, err := delFTS.ExecContext(ctx, p.doc.ID); err != nil {
					return err
				}
				if _, err := delChunks.ExecContext(ctx, p.doc.ID); err != nil {
					return err
				}
			}
			if _, err := upsertDoc.ExecContext(ctx, p.doc.ID, p.doc.Path, p.doc.TextDigest); err != nil {
				return err
			}
			for ordinal, c := range p.chunks {
				res, err := insChunk.ExecContext(ctx, p.doc.ID, ordinal, c.startLine, c.endLine, c.ntok, c.vec)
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

		for _, d := range deletes {
			var curPath, curDigest string
			err := getDoc.QueryRowContext(ctx, d.id).Scan(&curPath, &curDigest)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if curPath != d.path || curDigest != d.digest {
				continue
			}
			var oldCount, oldTokens int64
			if err := chunkStats.QueryRowContext(ctx, d.id).Scan(&oldCount, &oldTokens); err != nil {
				return err
			}
			deltaChunks -= oldCount
			deltaTokens -= oldTokens
			if _, err := delFTS.ExecContext(ctx, d.id); err != nil {
				return err
			}
			if _, err := delChunks.ExecContext(ctx, d.id); err != nil {
				return err
			}
			if _, err := delDoc.ExecContext(ctx, d.id); err != nil {
				return err
			}
		}

		if deltaChunks != 0 || deltaTokens != 0 {
			if _, err := conn.ExecContext(ctx, `UPDATE corpus_stats SET chunk_count = chunk_count + ?, total_tokens = total_tokens + ? WHERE id = 1`, deltaChunks, deltaTokens); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *onlineAnswerStore) snapshot(ctx context.Context, query string, dims int, allowed map[string]storedOnlineDoc) (*OnlineAnswerIndex, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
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

func scanOnlineChunks(ctx context.Context, tx *sql.Tx, dims int, allowed map[string]storedOnlineDoc) (scannedOnlineChunks, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.cid, d.id, d.path, d.digest, c.start_line, c.end_line, c.ntok, c.vec FROM chunks c JOIN docs d ON d.id = c.doc_id ORDER BY d.path, c.ordinal`)
	if err != nil {
		return scannedOnlineChunks{}, err
	}
	defer func() { _ = rows.Close() }()
	out := scannedOnlineChunks{cids: map[int64]int{}}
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
		want, ok := allowed[docID]
		if !ok || digest != want.digest || path != want.path {
			continue
		}
		if len(vecBlob) != dims*4 || ntok < 0 || startLine < 1 || endLine < startLine {
			return scannedOnlineChunks{}, fmt.Errorf("online answer chunk %d invalid", cid)
		}
		out.cids[cid] = len(out.chunks)
		out.chunks = append(out.chunks, semsearch.Chunk{Path: path, StartLine: startLine, EndLine: endLine})
		out.vectors = append(out.vectors, decodeVectorLE(vecBlob, dims))
		out.lengths = append(out.lengths, ntok)
		out.totalTokens += ntok
	}
	if err := rows.Err(); err != nil {
		return scannedOnlineChunks{}, err
	}
	return out, nil
}

func queryOnlinePostings(ctx context.Context, tx *sql.Tx, term string, cids map[int64]int) ([]rank.BM25Posting, error) {
	rows, err := tx.QueryContext(ctx, `SELECT doc, count(*) FROM fts_vocab WHERE term = ? GROUP BY doc`, term)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []rank.BM25Posting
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
