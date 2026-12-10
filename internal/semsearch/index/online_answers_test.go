package index

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/yasyf/cc-context/internal/semsearch"
	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

type feedLogEntry struct {
	seq uint64
	id  string
}

type onlineAnswerFeed struct {
	mu      sync.Mutex
	epoch   string
	seq     uint64
	minSeq  uint64
	members map[string]AnswerChange
	log     []feedLogEntry
	calls   []AnswerFeedCursor
	err     error
}

func newOnlineAnswerFeed(epoch string) *onlineAnswerFeed {
	return &onlineAnswerFeed{
		epoch:   epoch,
		members: map[string]AnswerChange{},
	}
}

func (f *onlineAnswerFeed) upsert(id, title, body, text string) AnswerChange {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	change := AnswerChange{
		ID:         id,
		Member:     true,
		TextDigest: contentHash(text),
		Title:      title,
		Body:       body,
		Text:       text,
	}
	f.members[id] = change
	f.log = append(f.log, feedLogEntry{seq: f.seq, id: id})
	return change
}

func (f *onlineAnswerFeed) remove(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	delete(f.members, id)
	f.log = append(f.log, feedLogEntry{seq: f.seq, id: id})
}

func (f *onlineAnswerFeed) rotateEpoch(epoch string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.epoch = epoch
	f.seq = 0
	f.minSeq = 0
	f.log = nil
}

func (f *onlineAnswerFeed) cursor() AnswerFeedCursor {
	f.mu.Lock()
	defer f.mu.Unlock()
	return AnswerFeedCursor{Epoch: f.epoch, Seq: f.seq}
}

func (f *onlineAnswerFeed) setError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *onlineAnswerFeed) resetCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

func (f *onlineAnswerFeed) recordedCalls() []AnswerFeedCursor {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *onlineAnswerFeed) snapshotMembers() []AnswerChange {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]AnswerChange, 0, len(f.members))
	for _, m := range f.members {
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b AnswerChange) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func (f *onlineAnswerFeed) AnswerChanges(ctx context.Context, since AnswerFeedCursor) ([]AnswerChange, AnswerFeedCursor, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, AnswerFeedCursor{}, false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, since)
	if f.err != nil {
		return nil, AnswerFeedCursor{}, false, f.err
	}
	next := AnswerFeedCursor{Epoch: f.epoch, Seq: f.seq}
	if f.epoch == "" || since.Epoch == "" || since.Epoch != f.epoch || since.Seq > f.seq || (f.minSeq > 0 && since.Seq < f.minSeq) {
		out := make([]AnswerChange, 0, len(f.members))
		for _, m := range f.members {
			out = append(out, m)
		}
		slices.SortFunc(out, func(a, b AnswerChange) int { return strings.Compare(b.ID, a.ID) })
		return out, next, true, nil
	}
	if since.Seq == f.seq {
		return nil, next, false, nil
	}
	seen := map[string]bool{}
	ids := make([]string, 0, len(f.log))
	for _, entry := range f.log {
		if entry.seq <= since.Seq || seen[entry.id] {
			continue
		}
		seen[entry.id] = true
		ids = append(ids, entry.id)
	}
	changes := make([]AnswerChange, 0, len(ids))
	for _, id := range ids {
		if m, ok := f.members[id]; ok {
			changes = append(changes, m)
		} else {
			changes = append(changes, AnswerChange{ID: id, Member: false})
		}
	}
	return changes, next, false, nil
}

func (f *onlineAnswerFeed) onlineFeed(filter string) OnlineAnswerFeed {
	return OnlineAnswerFeed{Filter: filter, Source: f}
}

type onlineAnswerChunker struct{ calls atomic.Int64 }

func (c *onlineAnswerChunker) ID() string { return "online-test-v1" }

func (c *onlineAnswerChunker) ChunkFile(_ context.Context, path, _, text string) []semsearch.Chunk {
	c.calls.Add(1)
	return []semsearch.Chunk{{Path: path, StartLine: 1, EndLine: 3, Content: text}}
}

type onlineAltChunker struct{}

func (onlineAltChunker) ID() string { return "online-alt-v1" }

func (onlineAltChunker) ChunkFile(_ context.Context, path, _, text string) []semsearch.Chunk {
	return []semsearch.Chunk{{Path: path, StartLine: 1, EndLine: 3, Content: text}}
}

type barrierEmbedder struct {
	dims    int
	mu      sync.Mutex
	waiting int
	target  int
	ready   chan struct{}
	encoded atomic.Int64
}

func newBarrierEmbedder(dims, target int) *barrierEmbedder {
	return &barrierEmbedder{dims: dims, target: target, ready: make(chan struct{})}
}

func (b *barrierEmbedder) Dims() int { return b.dims }

func (b *barrierEmbedder) Encode(ctx context.Context, texts []string) ([][]float32, error) {
	b.encoded.Add(int64(len(texts)))
	b.mu.Lock()
	b.waiting++
	if b.waiting == b.target {
		close(b.ready)
	}
	b.mu.Unlock()
	select {
	case <-b.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = detVec(text, b.dims)
	}
	return out, nil
}

type hookEmbedder struct {
	dims     int
	onEncode func(ctx context.Context) error
}

func (h *hookEmbedder) Dims() int { return h.dims }

func (h *hookEmbedder) Encode(ctx context.Context, texts []string) ([][]float32, error) {
	if h.onEncode != nil {
		if err := h.onEncode(ctx); err != nil {
			return nil, err
		}
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = detVec(text, h.dims)
	}
	return out, nil
}

func onlineAnswerFixture(n int) (*onlineAnswerFeed, []string) {
	feed := newOnlineAnswerFeed("epoch-A")
	ids := make([]string, 0, n)
	for i := range n {
		id := fmt.Sprintf("%07x", i)
		title := fmt.Sprintf("Answer %d", i)
		body := fmt.Sprintf("alpha beta foo_bar Unicode é κόσμος %d", i%3)
		text := fmt.Sprintf("# %s\n\n%s", title, body)
		feed.upsert(id, title, body, text)
		ids = append(ids, id)
	}
	return feed, ids
}

func inMemoryAnswerFeed(ctx context.Context, feed *onlineAnswerFeed, chunker Chunker, dims int) ([]semsearch.Chunk, [][]float32) {
	members := feed.snapshotMembers()
	slices.SortFunc(members, func(a, b AnswerChange) int { return strings.Compare(answerPath(a.ID), answerPath(b.ID)) })
	var chunks []semsearch.Chunk
	var vectors [][]float32
	for _, m := range members {
		if len(m.Text) > maxFileBytes || (len(m.Text) < emptyFileBytes && strings.TrimSpace(m.Text) == "") {
			continue
		}
		path := answerPath(m.ID)
		docChunks := chunker.ChunkFile(ctx, path, DetectLanguage(path), m.Text)
		for _, c := range docChunks {
			c.Path = m.ID + ".md"
			chunks = append(chunks, c)
			vectors = append(vectors, detVec(c.Content, dims))
		}
	}
	return chunks, vectors
}

func readStoredCursor(t *testing.T, dbPath string) (AnswerFeedCursor, bool) {
	t.Helper()
	store, err := openOnlineAnswers(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	state, err := readOnlineStoreState(t.Context(), store.db)
	if closeErr := store.close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	return state.cursor, state.hasCursor
}

func TestOnlineAnswersSyncFromEmptyRankParity(t *testing.T) {
	feed, _ := onlineAnswerFixture(32)
	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}
	chunks, vectors := inMemoryAnswerFeed(t.Context(), feed, chunker, emb.Dims())
	root := t.TempDir()

	queries := []string{"alpha beta alpha", "0000001", "é κόσμος", "the alpha of beta", "foo_bar", "nomatch", ""}
	for _, query := range queries {
		idx, err := LoadOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", query, -1)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []int{1, 5, 40} {
			for _, qvec := range [][]float32{detVec(query, emb.Dims()), make([]float32, emb.Dims())} {
				want := rank.Rank(query, qvec, chunks, vectors, rank.Options{TopK: k})
				got := rank.Answers(query, qvec, idx, k)
				for i := range want {
					want[i].Content = ""
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("rank differs query=%q k=%d\ngot=%v\nwant=%v", query, k, got, want)
				}
			}
		}
	}

	files, err := filepath.Glob(filepath.Join(root, "ccx", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || !strings.HasPrefix(filepath.Base(files[0]), "answers-") || !strings.HasSuffix(files[0], ".sqlite") {
		t.Fatalf("cache files=%v, want one answers-<identity>.sqlite", files)
	}
}

func TestOnlineAnswersDefaultChunkerParityWithMultiChunkAndOversized(t *testing.T) {
	feed, ids := onlineAnswerFixture(4)
	firstText := feed.members[ids[0]].Text + strings.Repeat("\n\n## Heading\n\nalpha é κόσμος text across chunk boundaries.\n", 500)
	feed.upsert(ids[0], "Answer 0", "multi chunk", firstText)
	feed.upsert(ids[3], "Answer 3", "oversized", strings.Repeat("x", maxFileBytes+1))

	emb := &countingEmbedder{}
	chunks, vectors := inMemoryAnswerFeed(t.Context(), feed, DefaultChunker(), emb.Dims())
	root := t.TempDir()

	for _, query := range []string{"alpha alpha", "é κόσμος", "Heading", "absent"} {
		idx, err := LoadOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, DefaultChunker(), "model", query, -1)
		if err != nil {
			t.Fatal(err)
		}
		if idx.Len() != len(chunks) {
			t.Fatalf("chunk count=%d want=%d", idx.Len(), len(chunks))
		}
		for i, vector := range vectors {
			if !reflect.DeepEqual(idx.vectors[i], vector) {
				t.Fatalf("vector %d differs", i)
			}
		}
		for _, k := range []int{1, 5, 20} {
			qvec := detVec(query, emb.Dims())
			want := rank.Rank(query, qvec, chunks, vectors, rank.Options{TopK: k})
			got := rank.Answers(query, qvec, idx, k)
			for i := range want {
				want[i].Content = ""
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("default chunker rank differs query=%q k=%d\ngot=%v\nwant=%v", query, k, got, want)
			}
		}
	}
}

func TestOnlineAnswersCaughtUpQueryDoesNoFullDiffOrWrite(t *testing.T) {
	feed, _ := onlineAnswerFixture(32)
	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}
	root := t.TempDir()

	if err := SyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}
	if chunker.calls.Load() != 32 || emb.encoded != 32 {
		t.Fatalf("cold sync chunks/embed=%d/%d, want 32/32", chunker.calls.Load(), emb.encoded)
	}

	dbPath := onlineAnswerPath(root, "", "test-model", chunker, emb.Dims())
	beforeInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	feed.resetCalls()
	chunker.calls.Store(0)
	emb.encoded = 0
	store, _, filter, stats, err := openAndSyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), dbPath, chunker, -1, false)
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := store.close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if filter != nil {
		t.Fatalf("caught-up filter=%+v, want nil", filter)
	}
	if stats.fullDocDiffs != 0 || stats.deltaLookups != 0 || stats.embeddedDocs != 0 || stats.writes != 0 {
		t.Fatalf("caught-up stats=%+v, want all zero", stats)
	}
	if calls := feed.recordedCalls(); len(calls) != 1 || calls[0] != feed.cursor() {
		t.Fatalf("caught-up feed calls=%+v, want [%+v]", calls, feed.cursor())
	}
	if chunker.calls.Load() != 0 || emb.encoded != 0 {
		t.Fatalf("caught-up chunks/embed=%d/%d, want 0/0", chunker.calls.Load(), emb.encoded)
	}

	afterInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	afterBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) || !bytes.Equal(afterBytes, beforeBytes) {
		t.Fatalf("caught-up query modified sqlite file: mtime %v->%v", beforeInfo.ModTime(), afterInfo.ModTime())
	}

	dsn, err := onlineAnswerDSN(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	locker, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locker.Close() }()
	conn, err := locker.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `BEGIN IMMEDIATE`); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, queryErr := LoadOnlineAnswers(ctx, emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
	_, _ = conn.ExecContext(t.Context(), `ROLLBACK`)
	_ = conn.Close()
	_ = locker.Close()
	if queryErr != nil {
		t.Fatalf("caught-up query failed while write lock was held: %v", queryErr)
	}
}

func TestOnlineAnswersEditReembedsOnlyChangedAndMatchesFresh(t *testing.T) {
	feed, ids := onlineAnswerFixture(32)
	targetID := ids[0]
	targetText := "# Target\n\noldtoken_only alpha beta\n" + strings.Repeat("\n## Section\n\nrepeated paragraph for multi chunk edit.\n", 80)
	feed.upsert(targetID, "Target", "oldtoken_only alpha beta", targetText)

	emb := &countingEmbedder{}
	root := t.TempDir()
	if err := SyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, DefaultChunker(), "test-model"); err != nil {
		t.Fatal(err)
	}

	editedText := "# Target updated\n\nnewtoken_only alpha gamma\n"
	feed.upsert(targetID, "Target updated", "newtoken_only alpha gamma", editedText)
	wantChunks := len(DefaultChunker().ChunkFile(t.Context(), answerPath(targetID), DetectLanguage(answerPath(targetID)), editedText))

	emb.encoded = 0
	dbPath := onlineAnswerPath(root, "", "test-model", DefaultChunker(), emb.Dims())
	store, _, _, stats, err := openAndSyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), dbPath, DefaultChunker(), -1, false)
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := store.close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if stats.fullDocDiffs != 0 || stats.deltaLookups != 1 || stats.embeddedDocs != 1 || emb.encoded != wantChunks {
		t.Fatalf("delta edit stats=%+v embed=%d, want fullDocDiffs=0 deltaLookups=1 embeddedDocs=1 embed=%d", stats, emb.encoded, wantChunks)
	}

	answers, err := MatchOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, DefaultChunker(), "test-model", "newtoken_only", -1, func(idx *OnlineAnswerIndex) ([]string, error) {
		hits := rank.Answers("newtoken_only", detVec("newtoken_only", emb.Dims()), idx, 1)
		out := make([]string, len(hits))
		for i, h := range hits {
			out[i] = strings.TrimSuffix(h.FilePath, ".md")
		}
		return out, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(answers) != 1 || answers[0].ID != targetID || answers[0].Title != "Target updated" || answers[0].Body != "newtoken_only alpha gamma" {
		t.Fatalf("hydrated edit=%+v, want target %s updated title/body", answers, targetID)
	}

	freshRoot := t.TempDir()
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), freshRoot, DefaultChunker(), "test-model"); err != nil {
		t.Fatal(err)
	}

	for _, query := range []string{"oldtoken_only", "newtoken_only", "alpha beta", "0000001", ""} {
		gotIdx, err := LoadOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, DefaultChunker(), "test-model", query, -1)
		if err != nil {
			t.Fatal(err)
		}
		wantIdx, err := LoadOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), freshRoot, DefaultChunker(), "test-model", query, -1)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []int{1, 5, 40} {
			qvec := detVec(query, emb.Dims())
			got := rank.Answers(query, qvec, gotIdx, k)
			want := rank.Answers(query, qvec, wantIdx, k)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("edited store differs from fresh query=%q k=%d\ngot=%v\nwant=%v", query, k, got, want)
			}
		}
	}
}

func TestOnlineAnswersDeleteDisappearsAndMatchesFresh(t *testing.T) {
	feed, ids := onlineAnswerFixture(32)
	removedIDs := slices.Clone(ids[:5])
	feed.upsert(removedIDs[0], "Removed", "removed_only_token unique_deleted_term", "# Removed\n\nremoved_only_token unique_deleted_term")

	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}
	root := t.TempDir()
	if err := SyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}

	for _, id := range removedIDs {
		feed.remove(id)
	}
	chunker.calls.Store(0)
	emb.encoded = 0
	dbPath := onlineAnswerPath(root, "", "test-model", chunker, emb.Dims())
	store, _, _, stats, err := openAndSyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), dbPath, chunker, -1, false)
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := store.close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if stats.fullDocDiffs != 0 || stats.embeddedDocs != 0 || chunker.calls.Load() != 0 || emb.encoded != 0 {
		t.Fatalf("delete sync stats=%+v chunks=%d embed=%d, want 0 full diffs and 0 embeds", stats, chunker.calls.Load(), emb.encoded)
	}

	removedSet := map[string]bool{}
	for _, id := range removedIDs {
		removedSet[id+".md"] = true
	}

	freshRoot := t.TempDir()
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), freshRoot, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}

	for _, query := range []string{"removed_only_token", "alpha beta", "0000001", ""} {
		gotIdx, err := LoadOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", query, -1)
		if err != nil {
			t.Fatal(err)
		}
		wantIdx, err := LoadOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), freshRoot, chunker, "test-model", query, -1)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []int{1, 5, 40} {
			qvec := detVec(query, emb.Dims())
			got := rank.Answers(query, qvec, gotIdx, k)
			want := rank.Answers(query, qvec, wantIdx, k)
			for _, hit := range got {
				if removedSet[hit.FilePath] {
					t.Fatalf("removed member %s appeared in results for query=%q", hit.FilePath, query)
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("post-delete store differs from fresh query=%q k=%d\ngot=%v\nwant=%v", query, k, got, want)
			}
		}
	}
}

func TestOnlineAnswersResetNewEpochReconcilesToExactMemberSet(t *testing.T) {
	feed, ids := onlineAnswerFixture(10)
	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}
	root := t.TempDir()
	if err := SyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}

	feed.rotateEpoch("epoch-B")
	feed.remove(ids[0])
	feed.remove(ids[1])
	feed.upsert(ids[2], "Edited 2", "reset_edited_token", "# Edited 2\n\nreset_edited_token alpha")
	addedID := "added01"
	feed.upsert(addedID, "Added", "reset_added_token", "# Added\n\nreset_added_token alpha")

	chunker.calls.Store(0)
	emb.encoded = 0
	gotIdx, err := LoadOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
	if err != nil {
		t.Fatal(err)
	}
	if emb.encoded != 2 || chunker.calls.Load() != 2 {
		t.Fatalf("reset embedded=%d chunked=%d, want 2/2 (edited + added only)", emb.encoded, chunker.calls.Load())
	}

	dbPath := onlineAnswerPath(root, "", "test-model", chunker, emb.Dims())
	cur, ok := readStoredCursor(t, dbPath)
	if !ok || cur != feed.cursor() {
		t.Fatalf("stored cursor=(%+v, %v), want (%+v, true)", cur, ok, feed.cursor())
	}

	freshRoot := t.TempDir()
	wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), freshRoot, chunker, "test-model", "alpha", -1)
	if err != nil {
		t.Fatal(err)
	}
	if gotIdx.Len() != wantIdx.Len() || gotIdx.Len() != 9 {
		t.Fatalf("post-reset len=%d want=%d (9)", gotIdx.Len(), wantIdx.Len())
	}
	qvec := detVec("alpha", emb.Dims())
	if got, want := rank.Answers("alpha", qvec, gotIdx, 20), rank.Answers("alpha", qvec, wantIdx, 20); !reflect.DeepEqual(got, want) {
		t.Fatalf("post-reset rank differs:\ngot=%v\nwant=%v", got, want)
	}

	feed.resetCalls()
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}
	if calls := feed.recordedCalls(); len(calls) != 1 || calls[0] != (AnswerFeedCursor{}) {
		t.Fatalf("SyncOnlineAnswers since=%+v, want zero cursor", calls)
	}
}

func TestOnlineAnswersConcurrentSyncs(t *testing.T) {
	t.Run("cold same corpus", func(t *testing.T) {
		feed, _ := onlineAnswerFixture(32)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()

		var group errgroup.Group
		for range 2 {
			group.Go(func() error {
				return SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model")
			})
		}
		if err := group.Wait(); err != nil {
			t.Fatal(err)
		}

		freshRoot := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), freshRoot, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		gotIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model", "alpha beta", -1)
		if err != nil {
			t.Fatal(err)
		}
		wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), freshRoot, chunker, "test-model", "alpha beta", -1)
		if err != nil {
			t.Fatal(err)
		}
		qvec := detVec("alpha beta", 8)
		if got, want := rank.Answers("alpha beta", qvec, gotIdx, 32), rank.Answers("alpha beta", qvec, wantIdx, 32); !reflect.DeepEqual(got, want) {
			t.Fatalf("concurrent cold sync rank differs:\ngot=%v\nwant=%v", got, want)
		}
	})

	t.Run("two concurrent queries over one delta apply once and cursor ends at next", func(t *testing.T) {
		feed, _ := onlineAnswerFixture(16)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		deltaID := "delta01"
		feed.upsert(deltaID, "Delta title", "delta_only_token alpha", "# Delta title\n\ndelta_only_token alpha")
		wantNext := feed.cursor()

		dbPath := onlineAnswerPath(root, "", "test-model", chunker, 8)
		barrier := newBarrierEmbedder(8, 2)
		var writes atomic.Int64
		var group errgroup.Group
		for range 2 {
			group.Go(func() error {
				store, _, _, stats, err := openAndSyncOnlineAnswers(t.Context(), barrier, feed.onlineFeed(""), dbPath, chunker, 32, false)
				if err != nil {
					return err
				}
				writes.Add(int64(stats.writes))
				return store.close()
			})
		}
		if err := group.Wait(); err != nil {
			t.Fatal(err)
		}
		if writes.Load() != 1 {
			t.Fatalf("concurrent delta writes=%d, want 1", writes.Load())
		}
		cur, ok := readStoredCursor(t, dbPath)
		if !ok || cur != wantNext {
			t.Fatalf("cursor=(%+v, %v), want (%+v, true)", cur, ok, wantNext)
		}

		freshRoot := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), freshRoot, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		emb := &countingEmbedder{}
		gotIdx, err := LoadOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "delta_only_token", -1)
		if err != nil {
			t.Fatal(err)
		}
		if emb.encoded != 0 || gotIdx.Len() != 17 {
			t.Fatalf("post-concurrent load embed=%d len=%d, want 0/17", emb.encoded, gotIdx.Len())
		}
		wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), freshRoot, chunker, "test-model", "delta_only_token", -1)
		if err != nil {
			t.Fatal(err)
		}
		qvec := detVec("delta_only_token", 8)
		if got, want := rank.Answers("delta_only_token", qvec, gotIdx, 20), rank.Answers("delta_only_token", qvec, wantIdx, 20); !reflect.DeepEqual(got, want) {
			t.Fatalf("post-concurrent delta rank differs:\ngot=%v\nwant=%v", got, want)
		}
	})
}

func TestOnlineAnswersStoreIdentityAndPartitioning(t *testing.T) {
	feed, _ := onlineAnswerFixture(16)
	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}
	root := t.TempDir()

	if err := SyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "model-A"); err != nil {
		t.Fatal(err)
	}

	feed.rotateEpoch("epoch-B")
	chunker.calls.Store(0)
	emb.encoded = 0
	if err := SyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "model-A"); err != nil {
		t.Fatal(err)
	}
	if chunker.calls.Load() != 0 || emb.encoded != 0 {
		t.Fatalf("epoch rotation with identical members embedded work: chunks=%d embed=%d", chunker.calls.Load(), emb.encoded)
	}
	files, err := filepath.Glob(filepath.Join(root, "ccx", "answers-*.sqlite"))
	if err != nil || len(files) != 1 {
		t.Fatalf("sqlite files after epoch rotation=%v err=%v, want 1", files, err)
	}

	for _, tc := range []struct {
		name    string
		filter  string
		model   string
		chunker Chunker
		emb     Embedder
	}{
		{name: "filter", filter: `{"labels":["scope:other"]}`, model: "model-A", chunker: chunker, emb: &countingEmbedder{}},
		{name: "model", filter: "", model: "model-B", chunker: chunker, emb: &countingEmbedder{}},
		{name: "chunker", filter: "", model: "model-A", chunker: onlineAltChunker{}, emb: &countingEmbedder{}},
		{name: "dims", filter: "", model: "model-A", chunker: chunker, emb: &dimsEmbedder{dims: 16}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunker.calls.Store(0)
			if err := SyncOnlineAnswers(t.Context(), tc.emb, feed.onlineFeed(tc.filter), root, tc.chunker, tc.model); err != nil {
				t.Fatal(err)
			}
			expectedFiles := 2
			gotFiles, globErr := filepath.Glob(filepath.Join(root, "ccx", "answers-*.sqlite"))
			if globErr != nil || len(gotFiles) < expectedFiles {
				t.Fatalf("identity change %s did not create separate store: files=%v err=%v", tc.name, gotFiles, globErr)
			}
		})
	}
}

func seedV09656Store(t *testing.T, dbPath string, docs []AnswerChange, chunker Chunker, dims int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	dsn, err := onlineAnswerDSN(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var mode string
	if err := db.QueryRowContext(t.Context(), `PRAGMA journal_mode=WAL`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS docs(id TEXT PRIMARY KEY, path TEXT NOT NULL, digest TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS chunks(cid INTEGER PRIMARY KEY, doc_id TEXT NOT NULL, ordinal INTEGER NOT NULL, start_line INTEGER NOT NULL, end_line INTEGER NOT NULL, ntok INTEGER NOT NULL, vec BLOB NOT NULL)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS chunks_doc_ordinal ON chunks(doc_id, ordinal)`,
		`CREATE TABLE IF NOT EXISTS corpus_stats(id INTEGER PRIMARY KEY CHECK (id = 1), chunk_count INTEGER NOT NULL, total_tokens INTEGER NOT NULL)`,
		`INSERT OR IGNORE INTO corpus_stats(id, chunk_count, total_tokens) VALUES (1, 0, 0)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS fts USING fts5(body, content='', contentless_delete=1, tokenize="unicode61 tokenchars '_'")`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS fts_vocab USING fts5vocab(fts, instance)`,
	} {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	var chunkCount, totalTokens int64
	for _, doc := range docs {
		short := ShortAnswerID(doc.ID)
		path := short + ".md"
		if _, err := db.ExecContext(t.Context(), `INSERT INTO docs(id, path, digest) VALUES (?, ?, ?)`, short, path, doc.TextDigest); err != nil {
			t.Fatal(err)
		}
		chunks := chunker.ChunkFile(t.Context(), path, DetectLanguage(path), doc.Text)
		for idx, c := range chunks {
			tokens := rank.Tokenize(rank.EnrichForBM25(c))
			res, err := db.ExecContext(t.Context(),
				`INSERT INTO chunks(doc_id, ordinal, start_line, end_line, ntok, vec) VALUES (?, ?, ?, ?, ?, ?)`,
				short, idx, c.StartLine, c.EndLine, len(tokens), encodeVectorLE(detVec(c.Content, dims)),
			)
			if err != nil {
				t.Fatal(err)
			}
			rowID, err := res.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(t.Context(), `INSERT INTO fts(rowid, body) VALUES (?, ?)`, rowID, strings.Join(tokens, " ")); err != nil {
				t.Fatal(err)
			}
			chunkCount++
			totalTokens += int64(len(tokens))
		}
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE corpus_stats SET chunk_count = ?, total_tokens = ? WHERE id = 1`, chunkCount, totalTokens); err != nil {
		t.Fatal(err)
	}
}

func TestOnlineAnswersUpgradeFromV09656InPlace(t *testing.T) {
	chunker := &onlineAnswerChunker{}
	root := t.TempDir()
	dbPath := onlineAnswerPath(root, "", "test-model", chunker, 8)

	feed := newOnlineAnswerFeed("epoch-v2")
	legacyDocs := make([]AnswerChange, 0, 12)
	unchangedIDs := make([]string, 0, 10)
	for i := range 10 {
		id := fmt.Sprintf("a000%03x%s", i, strings.Repeat("1", 33))
		title := fmt.Sprintf("Durable rule %d", i)
		body := fmt.Sprintf("alpha legacy_rule_%d body", i)
		text := fmt.Sprintf("# %s\n\n%s", title, body)
		c := feed.upsert(id, title, body, text)
		legacyDocs = append(legacyDocs, c)
		unchangedIDs = append(unchangedIDs, id)
	}

	editedID := "b000001" + strings.Repeat("2", 33)
	oldEditedText := "# Old edited\n\nalpha old_version_only"
	legacyDocs = append(legacyDocs, AnswerChange{
		ID:         editedID,
		Member:     true,
		TextDigest: contentHash(oldEditedText),
		Title:      "Old edited",
		Body:       "alpha old_version_only",
		Text:       oldEditedText,
	})
	feed.upsert(editedID, "New edited", "alpha new_version_only", "# New edited\n\nalpha new_version_only")

	deletedID := "c000001" + strings.Repeat("3", 33)
	deletedText := "# Deleted\n\nalpha deleted_legacy_only"
	legacyDocs = append(legacyDocs, AnswerChange{
		ID:         deletedID,
		Member:     true,
		TextDigest: contentHash(deletedText),
		Title:      "Deleted",
		Body:       "alpha deleted_legacy_only",
		Text:       deletedText,
	})

	addedID := "d000001" + strings.Repeat("4", 33)
	feed.upsert(addedID, "Brand new", "alpha brand_new_only", "# Brand new\n\nalpha brand_new_only")

	seedV09656Store(t, dbPath, legacyDocs, chunker, 8)

	emb := &countingEmbedder{}
	answers, err := MatchOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32, func(idx *OnlineAnswerIndex) ([]string, error) {
		hits := rank.Answers("alpha", detVec("alpha", emb.Dims()), idx, 30)
		out := make([]string, len(hits))
		for i, h := range hits {
			out[i] = strings.TrimSuffix(h.FilePath, ".md")
		}
		return out, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if emb.encoded != 2 {
		t.Fatalf("v0.96.56 upgrade embedded %d docs, want 2 (edited + added only; 10 unchanged skipped)", emb.encoded)
	}
	byID := map[string]OnlineAnswer{}
	for _, a := range answers {
		byID[a.ID] = a
	}
	if len(byID) != 12 {
		t.Fatalf("upgraded answer count=%d, want 12", len(byID))
	}
	if _, leaked := byID[deletedID]; leaked {
		t.Fatalf("deleted legacy doc %s leaked after upgrade", deletedID)
	}
	if got := byID[unchangedIDs[0]]; got.Title != "Durable rule 0" || got.Body != "alpha legacy_rule_0 body" {
		t.Fatalf("unchanged hydrated=%+v, want title/body populated", got)
	}
	if got := byID[editedID]; got.Title != "New edited" || got.Body != "alpha new_version_only" {
		t.Fatalf("edited hydrated=%+v, want new title/body", got)
	}
	if got := byID[addedID]; got.Title != "Brand new" || got.Body != "alpha brand_new_only" {
		t.Fatalf("added hydrated=%+v, want brand new title/body", got)
	}

	cur, ok := readStoredCursor(t, dbPath)
	if !ok || cur != feed.cursor() {
		t.Fatalf("upgraded cursor=(%+v, %v), want (%+v, true)", cur, ok, feed.cursor())
	}

	collidingNonMember := unchangedIDs[0][:7] + strings.Repeat("9", 33)
	feed.remove(collidingNonMember)
	followEmb := &countingEmbedder{}
	followIdx, err := LoadOnlineAnswers(t.Context(), followEmb, feed.onlineFeed(""), root, chunker, "test-model", "legacy_rule_0", 32)
	if err != nil {
		t.Fatal(err)
	}
	if followEmb.encoded != 0 || followIdx.Len() != 12 {
		t.Fatalf("7-char colliding delete affected member: embed=%d len=%d, want 0/12", followEmb.encoded, followIdx.Len())
	}

	freshRoot := t.TempDir()
	wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), freshRoot, chunker, "test-model", "alpha", -1)
	if err != nil {
		t.Fatal(err)
	}
	gotIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
	if err != nil {
		t.Fatal(err)
	}
	qvec := detVec("alpha", 8)
	if got, want := rank.Answers("alpha", qvec, gotIdx, 20), rank.Answers("alpha", qvec, wantIdx, 20); !reflect.DeepEqual(got, want) {
		t.Fatalf("upgraded rank differs from fresh:\ngot=%v\nwant=%v", got, want)
	}
}

func TestOnlineAnswersDeltaCapAndFilteredFallback(t *testing.T) {
	feed, ids := onlineAnswerFixture(33)
	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}
	root := t.TempDir()

	idx, err := LoadOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32)
	if err != nil {
		t.Fatal(err)
	}
	if idx.Len() != 0 || emb.encoded != 0 {
		t.Fatalf("cold over-cap load len=%d embed=%d, want 0/0", idx.Len(), emb.encoded)
	}
	hasStore, err := HasOnlineAnswers(root)
	if err != nil || hasStore {
		t.Fatalf("cold over-cap HasOnlineAnswers=(%v, %v), want (false, nil)", hasStore, err)
	}
	if _, err := os.Stat(filepath.Join(root, "ccx")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cold over-cap created ccx dir: %v", err)
	}

	if err := SyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}
	hasStore, err = HasOnlineAnswers(root)
	if err != nil || !hasStore {
		t.Fatalf("warm HasOnlineAnswers=(%v, %v), want (true, nil)", hasStore, err)
	}
	dbPath := onlineAnswerPath(root, "", "test-model", chunker, emb.Dims())
	preDeltaCursor, ok := readStoredCursor(t, dbPath)
	if !ok {
		t.Fatal("missing cursor after warm sync")
	}

	removedID := ids[0]
	editedID := ids[1]
	feed.remove(removedID)
	feed.upsert(editedID, "Edited over cap", "alpha changed_over_cap", "# Edited over cap\n\nalpha changed_over_cap")
	for i := range 33 {
		id := fmt.Sprintf("f%06x", i)
		feed.upsert(id, fmt.Sprintf("Extra %d", i), fmt.Sprintf("alpha extra_only_%d", i), fmt.Sprintf("# Extra %d\n\nalpha extra_only_%d", i, i))
	}

	chunker.calls.Store(0)
	emb.encoded = 0
	idx, err = LoadOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32)
	if err != nil {
		t.Fatal(err)
	}
	if chunker.calls.Load() != 0 || emb.encoded != 0 {
		t.Fatalf("over-cap load synced inline: chunks=%d embed=%d", chunker.calls.Load(), emb.encoded)
	}
	if idx.Len() != 31 {
		t.Fatalf("filtered fallback chunk count=%d, want 31 (33 - 1 deleted - 1 stale edited)", idx.Len())
	}
	afterOverCapCursor, ok := readStoredCursor(t, dbPath)
	if !ok || afterOverCapCursor != preDeltaCursor {
		t.Fatalf("over-cap advanced cursor from %+v to %+v", preDeltaCursor, afterOverCapCursor)
	}
	hits := rank.Answers("alpha", detVec("alpha", emb.Dims()), idx, 40)
	for _, hit := range hits {
		if hit.FilePath == removedID+".md" || hit.FilePath == editedID+".md" {
			t.Fatalf("excluded member %s leaked through filtered fallback", hit.FilePath)
		}
	}

	if err := SyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}
	caughtUpCursor, ok := readStoredCursor(t, dbPath)
	if !ok || caughtUpCursor != feed.cursor() {
		t.Fatalf("post-build-only cursor=(%+v, %v), want (%+v, true)", caughtUpCursor, ok, feed.cursor())
	}
}

func TestOnlineAnswersFailureAtomicityAndCancellation(t *testing.T) {
	feed, ids := onlineAnswerFixture(2)
	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := SyncOnlineAnswers(ctx, emb, feed.onlineFeed(""), t.TempDir(), chunker, "model"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation=%v, want context.Canceled", err)
	}

	root := t.TempDir()
	sentinel := errors.New("source failure")
	feed.setError(sentinel)
	if err := SyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "model"); !errors.Is(err, sentinel) {
		t.Fatalf("cold source failure=%v, want sentinel", err)
	}
	if hasStore, err := HasOnlineAnswers(root); err != nil || hasStore {
		t.Fatalf("cold failure left store behind: has=%v err=%v", hasStore, err)
	}

	feed.setError(nil)
	if err := SyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "model"); err != nil {
		t.Fatal(err)
	}
	dbPath := onlineAnswerPath(root, "", "model", chunker, emb.Dims())
	savedCursor, _ := readStoredCursor(t, dbPath)

	feed.upsert(ids[0], "Changed", "changed text", "# Changed\n\nchanged text")
	feed.setError(sentinel)
	if err := SyncOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "model"); !errors.Is(err, sentinel) {
		t.Fatalf("incremental failure=%v, want sentinel", err)
	}
	afterCursor, _ := readStoredCursor(t, dbPath)
	if afterCursor != savedCursor {
		t.Fatalf("failed sync mutated cursor %+v -> %+v", savedCursor, afterCursor)
	}
}

func TestOnlineAnswersStaleSyncDoesNotOverwriteNewerWrite(t *testing.T) {
	t.Run("edit vs newer edit", func(t *testing.T) {
		feed, ids := onlineAnswerFixture(2)
		targetID := ids[0]
		feed.upsert(targetID, "Target v0", "version0_only alpha", "# Target\n\nversion0_only alpha")

		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		feed.upsert(targetID, "Target v1", "version1_only alpha", "# Target\n\nversion1_only alpha")
		var v2Digest string
		var v2Cursor AnswerFeedCursor
		hookCalled := false
		embA := &hookEmbedder{
			dims: 8,
			onEncode: func(ctx context.Context) error {
				if hookCalled {
					return nil
				}
				hookCalled = true
				c := feed.upsert(targetID, "Target v2", "version2_only alpha", "# Target\n\nversion2_only alpha")
				v2Digest = c.TextDigest
				v2Cursor = feed.cursor()
				return SyncOnlineAnswers(ctx, &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model")
			},
		}
		if _, err := LoadOnlineAnswers(t.Context(), embA, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1); err != nil {
			t.Fatal(err)
		}
		if !hookCalled {
			t.Fatal("stale sync did not invoke embed hook")
		}

		dbPath := onlineAnswerPath(root, "", "test-model", chunker, 8)
		store, err := openOnlineAnswers(t.Context(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := store.readDocs(t.Context())
		state, stateErr := readOnlineStoreState(t.Context(), store.db)
		if closeErr := store.close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil || stateErr != nil {
			t.Fatalf("read error=%v stateErr=%v", err, stateErr)
		}
		if stored[targetID].digest != v2Digest || stored[targetID].title != "Target v2" || stored[targetID].body != "version2_only alpha" {
			t.Fatalf("stored=%+v, want v2 digest=%s", stored[targetID], v2Digest)
		}
		if !state.hasCursor || state.cursor != v2Cursor {
			t.Fatalf("cursor=(%+v, %v), want (%+v, true)", state.cursor, state.hasCursor, v2Cursor)
		}

		checkEmb := &countingEmbedder{}
		gotIdx, err := LoadOnlineAnswers(t.Context(), checkEmb, feed.onlineFeed(""), root, chunker, "test-model", "version2_only", -1)
		if err != nil {
			t.Fatal(err)
		}
		if checkEmb.encoded != 0 {
			t.Fatalf("v2 load re-embedded after stale sync: embed=%d", checkEmb.encoded)
		}
		freshRoot := t.TempDir()
		wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), freshRoot, chunker, "test-model", "version2_only", -1)
		if err != nil {
			t.Fatal(err)
		}
		qvec := detVec("version2_only", 8)
		if got, want := rank.Answers("version2_only", qvec, gotIdx, 5), rank.Answers("version2_only", qvec, wantIdx, 5); !reflect.DeepEqual(got, want) {
			t.Fatalf("post-stale-sync rank differs:\ngot=%v\nwant=%v", got, want)
		}
	})

	t.Run("edit vs concurrent delete", func(t *testing.T) {
		feed, ids := onlineAnswerFixture(2)
		targetID := ids[0]
		feed.upsert(targetID, "Target v0", "version0_only alpha", "# Target\n\nversion0_only alpha")

		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		feed.upsert(targetID, "Target v1", "version1_only alpha", "# Target\n\nversion1_only alpha")
		var deletedCursor AnswerFeedCursor
		hookCalled := false
		embA := &hookEmbedder{
			dims: 8,
			onEncode: func(ctx context.Context) error {
				if hookCalled {
					return nil
				}
				hookCalled = true
				feed.remove(targetID)
				deletedCursor = feed.cursor()
				return SyncOnlineAnswers(ctx, &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model")
			},
		}
		if _, err := LoadOnlineAnswers(t.Context(), embA, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1); err != nil {
			t.Fatal(err)
		}
		if !hookCalled {
			t.Fatal("stale sync did not invoke embed hook")
		}

		dbPath := onlineAnswerPath(root, "", "test-model", chunker, 8)
		store, err := openOnlineAnswers(t.Context(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := store.readDocs(t.Context())
		state, stateErr := readOnlineStoreState(t.Context(), store.db)
		if closeErr := store.close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil || stateErr != nil {
			t.Fatalf("read error=%v stateErr=%v", err, stateErr)
		}
		if _, resurrected := stored[targetID]; resurrected {
			t.Fatalf("stale sync resurrected deleted doc %s: stored=%v", targetID, stored)
		}
		if len(stored) != 1 || !state.hasCursor || state.cursor != deletedCursor {
			t.Fatalf("stored len=%d cursor=(%+v, %v), want len=1 cursor=%+v", len(stored), state.cursor, state.hasCursor, deletedCursor)
		}

		checkEmb := &countingEmbedder{}
		gotIdx, err := LoadOnlineAnswers(t.Context(), checkEmb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		if checkEmb.encoded != 0 || gotIdx.Len() != 1 {
			t.Fatalf("post-delete load embed=%d len=%d, want 0/1", checkEmb.encoded, gotIdx.Len())
		}
	})

	t.Run("insert vs newer insert", func(t *testing.T) {
		feed, _ := onlineAnswerFixture(1)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		newID := "new0001"
		feed.upsert(newID, "New v1", "insert_v1 alpha", "# New\n\ninsert_v1 alpha")
		var v2Digest string
		var v2Cursor AnswerFeedCursor
		hookCalled := false
		embA := &hookEmbedder{
			dims: 8,
			onEncode: func(ctx context.Context) error {
				if hookCalled {
					return nil
				}
				hookCalled = true
				c := feed.upsert(newID, "New v2", "insert_v2 alpha", "# New\n\ninsert_v2 alpha")
				v2Digest = c.TextDigest
				v2Cursor = feed.cursor()
				return SyncOnlineAnswers(ctx, &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model")
			},
		}
		if _, err := LoadOnlineAnswers(t.Context(), embA, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1); err != nil {
			t.Fatal(err)
		}
		if !hookCalled {
			t.Fatal("stale insert did not invoke embed hook")
		}

		dbPath := onlineAnswerPath(root, "", "test-model", chunker, 8)
		store, err := openOnlineAnswers(t.Context(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := store.readDocs(t.Context())
		state, stateErr := readOnlineStoreState(t.Context(), store.db)
		if closeErr := store.close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil || stateErr != nil {
			t.Fatalf("read error=%v stateErr=%v", err, stateErr)
		}
		if stored[newID].digest != v2Digest || !state.hasCursor || state.cursor != v2Cursor {
			t.Fatalf("stored=%+v cursor=(%+v, %v), want v2 digest=%s cursor=%+v", stored[newID], state.cursor, state.hasCursor, v2Digest, v2Cursor)
		}
	})
}

func TestOnlineAnswersSnapshotIsolationAndHydration(t *testing.T) {
	t.Run("concurrent write during ranking hydrates ranked snapshot", func(t *testing.T) {
		feed, ids := onlineAnswerFixture(2)
		targetID := ids[0]
		feed.upsert(targetID, "Snapshot v1", "snapshot_v1_token alpha", "# Snapshot v1\n\nsnapshot_v1_token alpha")
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		answers, err := MatchOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model", "snapshot_v1_token", -1, func(idx *OnlineAnswerIndex) ([]string, error) {
			feed.upsert(targetID, "Snapshot v2", "snapshot_v2_token alpha", "# Snapshot v2\n\nsnapshot_v2_token alpha")
			if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
				return nil, err
			}
			hits := rank.Answers("snapshot_v1_token", detVec("snapshot_v1_token", 8), idx, 1)
			out := make([]string, len(hits))
			for i, h := range hits {
				out[i] = strings.TrimSuffix(h.FilePath, ".md")
			}
			return out, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(answers) != 1 || answers[0].ID != targetID || answers[0].Title != "Snapshot v1" || answers[0].Body != "snapshot_v1_token alpha" {
			t.Fatalf("mixed snapshot hydration=%+v, want Snapshot v1", answers)
		}
	})

	t.Run("over-cap reset excludes deleted and digest-mismatched rows", func(t *testing.T) {
		feed, ids := onlineAnswerFixture(2)
		targetID := ids[0]
		keepID := ids[1]
		feed.upsert(targetID, "Target v0", "version0_only alpha", "# Target\n\nversion0_only alpha")
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		feed.rotateEpoch("epoch-overcap")
		feed.upsert(targetID, "Target v1", "version1_only alpha", "# Target\n\nversion1_only alpha")
		for i := range 35 {
			feed.upsert(fmt.Sprintf("ovr%04x", i), "Over", "alpha overcap", "# Over\n\nalpha overcap")
		}

		gotIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32)
		if err != nil {
			t.Fatal(err)
		}
		if gotIdx.Len() != 1 || gotIdx.Chunk(0).Path != keepID+".md" {
			t.Fatalf("digest-mismatched row leaked: len=%d chunks=%+v want=%s", gotIdx.Len(), gotIdx.chunks, keepID+".md")
		}
	})
}

type fixedCursorResetFeed struct {
	source *onlineAnswerFeed
	cursor AnswerFeedCursor
}

func (f fixedCursorResetFeed) AnswerChanges(ctx context.Context, _ AnswerFeedCursor) ([]AnswerChange, AnswerFeedCursor, bool, error) {
	return f.source.snapshotMembers(), f.cursor, true, ctx.Err()
}

func TestOnlineAnswersSameCursorResetDoesNotOverwriteNewerWrite(t *testing.T) {
	t.Run("edit vs newer edit", func(t *testing.T) {
		source, ids := onlineAnswerFixture(2)
		feed := OnlineAnswerFeed{Source: fixedCursorResetFeed{source: source, cursor: AnswerFeedCursor{Epoch: "old-writer-gap", Seq: 7}}}
		root := t.TempDir()
		chunker := &onlineAnswerChunker{}
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		target := ids[0]
		source.upsert(target, "V1", "stale alpha", "# V1\n\nstale alpha")
		var want AnswerChange
		emb := &hookEmbedder{dims: 8, onEncode: func(ctx context.Context) error {
			want = source.upsert(target, "V2", "new alpha", "# V2\n\nnew alpha")
			return SyncOnlineAnswers(ctx, &countingEmbedder{}, feed, root, chunker, "test-model")
		}}
		if err := SyncOnlineAnswers(t.Context(), emb, feed, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		store, err := openOnlineAnswers(t.Context(), onlineAnswerPath(root, "", "test-model", chunker, 8))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()
		stored, err := store.readDocs(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if stored[target].digest != want.TextDigest || stored[target].title != "V2" || stored[target].body != "new alpha" {
			t.Fatalf("stale reset overwrote newer reset: stored=%+v, want V2", stored[target])
		}
	})

	t.Run("edit vs concurrent delete", func(t *testing.T) {
		source, ids := onlineAnswerFixture(2)
		feed := OnlineAnswerFeed{Source: fixedCursorResetFeed{source: source, cursor: AnswerFeedCursor{Epoch: "old-writer-gap", Seq: 7}}}
		root := t.TempDir()
		chunker := &onlineAnswerChunker{}
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		target := ids[0]
		source.upsert(target, "V1", "stale alpha", "# V1\n\nstale alpha")
		emb := &hookEmbedder{dims: 8, onEncode: func(ctx context.Context) error {
			source.remove(target)
			return SyncOnlineAnswers(ctx, &countingEmbedder{}, feed, root, chunker, "test-model")
		}}
		if err := SyncOnlineAnswers(t.Context(), emb, feed, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		store, err := openOnlineAnswers(t.Context(), onlineAnswerPath(root, "", "test-model", chunker, 8))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()
		stored, err := store.readDocs(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, resurrected := stored[target]; resurrected {
			t.Fatalf("stale same-cursor reset resurrected deleted doc %s: stored=%+v", target, stored)
		}
	})

	t.Run("missing feed empty cursor", func(t *testing.T) {
		source, ids := onlineAnswerFixture(2)
		feed := OnlineAnswerFeed{Source: fixedCursorResetFeed{source: source}}
		root := t.TempDir()
		chunker := &onlineAnswerChunker{}
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		target := ids[0]
		source.upsert(target, "V1", "stale alpha", "# V1\n\nstale alpha")
		var want AnswerChange
		emb := &hookEmbedder{dims: 8, onEncode: func(ctx context.Context) error {
			want = source.upsert(target, "V2", "new alpha", "# V2\n\nnew alpha")
			return SyncOnlineAnswers(ctx, &countingEmbedder{}, feed, root, chunker, "test-model")
		}}
		if err := SyncOnlineAnswers(t.Context(), emb, feed, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		store, err := openOnlineAnswers(t.Context(), onlineAnswerPath(root, "", "test-model", chunker, 8))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()
		stored, err := store.readDocs(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if stored[target].digest != want.TextDigest || stored[target].title != "V2" {
			t.Fatalf("stale missing-feed reset overwrote newer reset: stored=%+v, want V2", stored[target])
		}
	})
}

type afterFeedRead struct {
	source AnswerFeedSource
	after  func() error
}

func (f afterFeedRead) AnswerChanges(ctx context.Context, since AnswerFeedCursor) ([]AnswerChange, AnswerFeedCursor, bool, error) {
	changes, next, reset, err := f.source.AnswerChanges(ctx, since)
	if err != nil {
		return nil, AnswerFeedCursor{}, false, err
	}
	if err := f.after(); err != nil {
		return nil, AnswerFeedCursor{}, false, err
	}
	return changes, next, reset, nil
}

func TestOnlineAnswersNoopSyncPreservesCallerMembership(t *testing.T) {
	t.Run("match", func(t *testing.T) {
		source, _ := onlineAnswerFixture(2)
		root := t.TempDir()
		chunker := &onlineAnswerChunker{}
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, source.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		otherSource := newOnlineAnswerFeed("other-binding")
		otherSource.upsert("ffff001", "Non-member", "alpha leak", "# Non-member\n\nalpha leak")
		feed := OnlineAnswerFeed{Source: afterFeedRead{source: source, after: func() error {
			return SyncOnlineAnswers(t.Context(), &countingEmbedder{}, otherSource.onlineFeed(""), root, chunker, "test-model")
		}}}
		answers, err := MatchOnlineAnswers(t.Context(), &countingEmbedder{}, feed, root, chunker, "test-model", "alpha", -1, func(idx *OnlineAnswerIndex) ([]string, error) {
			ids := make([]string, idx.Len())
			for i := range ids {
				ids[i] = strings.TrimSuffix(idx.Chunk(i).Path, ".md")
			}
			return ids, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, answer := range answers {
			if answer.ID == "ffff001" {
				t.Fatalf("query returned %q from other source: answer was never a member of caller feed", answer.Title)
			}
		}
		if len(answers) != 2 {
			t.Fatalf("match answers=%+v, want 2 caller members", answers)
		}
	})

	t.Run("load", func(t *testing.T) {
		source, _ := onlineAnswerFixture(2)
		root := t.TempDir()
		chunker := &onlineAnswerChunker{}
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, source.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		otherSource := newOnlineAnswerFeed("other-binding")
		otherSource.upsert("ffff001", "Non-member", "alpha leak", "# Non-member\n\nalpha leak")
		feed := OnlineAnswerFeed{Source: afterFeedRead{source: source, after: func() error {
			return SyncOnlineAnswers(t.Context(), &countingEmbedder{}, otherSource.onlineFeed(""), root, chunker, "test-model")
		}}}
		idx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, feed, root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		for i := range idx.Len() {
			if idx.Chunk(i).Path == "ffff001.md" {
				t.Fatalf("load returned non-member %s from other source", idx.Chunk(i).Path)
			}
		}
		if idx.Len() != 2 {
			t.Fatalf("load len=%d, want 2 caller members", idx.Len())
		}
	})

	t.Run("continuous concurrent replacement never leaks", func(t *testing.T) {
		source, _ := onlineAnswerFixture(2)
		root := t.TempDir()
		chunker := &onlineAnswerChunker{}
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, source.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		otherSource := newOnlineAnswerFeed("other-binding")
		var n atomic.Int64
		feed := OnlineAnswerFeed{Source: afterFeedRead{source: source, after: func() error {
			step := n.Add(1)
			otherSource.upsert("ffff001", fmt.Sprintf("Non-member %d", step), fmt.Sprintf("alpha leak %d", step), fmt.Sprintf("# Non-member %d\n\nalpha leak %d", step, step))
			return SyncOnlineAnswers(t.Context(), &countingEmbedder{}, otherSource.onlineFeed(""), root, chunker, "test-model")
		}}}
		answers, err := MatchOnlineAnswers(t.Context(), &countingEmbedder{}, feed, root, chunker, "test-model", "alpha", -1, func(idx *OnlineAnswerIndex) ([]string, error) {
			ids := make([]string, idx.Len())
			for i := range ids {
				ids[i] = strings.TrimSuffix(idx.Chunk(i).Path, ".md")
			}
			return ids, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, answer := range answers {
			if answer.ID == "ffff001" {
				t.Fatalf("query leaked %q from continuously replacing source", answer.Title)
			}
		}
	})
}

func TestOnlineAnswersColdResetDiscardedWhenStoreExists(t *testing.T) {
	source, _ := onlineAnswerFixture(1)
	root := t.TempDir()
	chunker := &onlineAnswerChunker{}
	changes, next, _, err := source.AnswerChanges(t.Context(), AnswerFeedCursor{})
	if err != nil {
		t.Fatal(err)
	}
	primed := OnlineAnswerFeed{
		Source:    source,
		ColdReset: &PrimedAnswerReset{Changes: changes, Next: next},
	}

	source.upsert("second1", "Second", "alpha second", "# Second\n\nalpha second")
	wantCursor := source.cursor()
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, source.onlineFeed(""), root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}

	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, primed, root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}
	dbPath := onlineAnswerPath(root, "", "test-model", chunker, 8)
	cur, ok := readStoredCursor(t, dbPath)
	if !ok || cur != wantCursor {
		t.Fatalf("cursor=(%+v, %v), want (%+v, true)", cur, ok, wantCursor)
	}
	store, err := openOnlineAnswers(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	docs, err := store.readDocs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := docs["second1"]; !exists {
		t.Fatalf("primed cold reset deleted newer row second1: docs=%v", docs)
	}
}

func TestOnlineAnswersConcurrentUpgradeFromV09656(t *testing.T) {
	chunker := &onlineAnswerChunker{}
	root := t.TempDir()
	dbPath := onlineAnswerPath(root, "", "test-model", chunker, 8)

	feed := newOnlineAnswerFeed("epoch-concurrent-upgrade")
	legacyDocs := make([]AnswerChange, 0, 12)
	unchangedIDs := make([]string, 0, 10)
	for i := range 10 {
		id := fmt.Sprintf("a100%03x%s", i, strings.Repeat("1", 33))
		title := fmt.Sprintf("Durable rule %d", i)
		body := fmt.Sprintf("alpha legacy_concurrent_%d body", i)
		text := fmt.Sprintf("# %s\n\n%s", title, body)
		legacyDocs = append(legacyDocs, feed.upsert(id, title, body, text))
		unchangedIDs = append(unchangedIDs, id)
	}

	editedID := "b100001" + strings.Repeat("2", 33)
	oldEditedText := "# Old edited\n\nalpha old_concurrent_edit"
	legacyDocs = append(legacyDocs, AnswerChange{
		ID:         editedID,
		Member:     true,
		TextDigest: contentHash(oldEditedText),
		Title:      "Old edited",
		Body:       "alpha old_concurrent_edit",
		Text:       oldEditedText,
	})
	feed.upsert(editedID, "New edited", "alpha new_concurrent_edit", "# New edited\n\nalpha new_concurrent_edit")

	deletedID := "c100001" + strings.Repeat("3", 33)
	deletedText := "# Deleted\n\nalpha deleted_concurrent"
	legacyDocs = append(legacyDocs, AnswerChange{
		ID:         deletedID,
		Member:     true,
		TextDigest: contentHash(deletedText),
		Title:      "Deleted",
		Body:       "alpha deleted_concurrent",
		Text:       deletedText,
	})

	addedID := "d100001" + strings.Repeat("4", 33)
	feed.upsert(addedID, "Brand new", "alpha added_concurrent", "# Brand new\n\nalpha added_concurrent")

	seedV09656Store(t, dbPath, legacyDocs, chunker, 8)

	var embeddedMu sync.Mutex
	var embeddedTexts []string
	makeEmb := func() Embedder {
		return &recordingOnlineEmbedder{
			dims: 8,
			record: func(texts []string) {
				embeddedMu.Lock()
				embeddedTexts = append(embeddedTexts, texts...)
				embeddedMu.Unlock()
			},
		}
	}

	start := make(chan struct{})
	results := make([][]OnlineAnswer, 2)
	var group errgroup.Group
	for i := range 2 {
		group.Go(func() error {
			<-start
			answers, err := MatchOnlineAnswers(t.Context(), makeEmb(), feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32, func(idx *OnlineAnswerIndex) ([]string, error) {
				hits := rank.Answers("alpha", detVec("alpha", 8), idx, 30)
				out := make([]string, len(hits))
				for j, h := range hits {
					out[j] = strings.TrimSuffix(h.FilePath, ".md")
				}
				return out, nil
			})
			results[i] = answers
			return err
		})
	}
	close(start)
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}

	for _, text := range embeddedTexts {
		if strings.Contains(text, "legacy_concurrent_") {
			t.Fatalf("concurrent v0.96.56 upgrade re-embedded unchanged doc: %q", text)
		}
	}
	for i, answers := range results {
		byID := map[string]OnlineAnswer{}
		for _, a := range answers {
			byID[a.ID] = a
		}
		if len(byID) != 12 {
			t.Fatalf("worker %d upgraded answer count=%d, want 12", i, len(byID))
		}
		if _, leaked := byID[deletedID]; leaked {
			t.Fatalf("worker %d leaked deleted doc %s", i, deletedID)
		}
		if got := byID[unchangedIDs[0]]; got.Title != "Durable rule 0" || got.Body != "alpha legacy_concurrent_0 body" {
			t.Fatalf("worker %d unchanged hydrated=%+v", i, got)
		}
		if got := byID[editedID]; got.Title != "New edited" || got.Body != "alpha new_concurrent_edit" {
			t.Fatalf("worker %d edited hydrated=%+v", i, got)
		}
		if got := byID[addedID]; got.Title != "Brand new" || got.Body != "alpha added_concurrent" {
			t.Fatalf("worker %d added hydrated=%+v", i, got)
		}
	}
	cur, ok := readStoredCursor(t, dbPath)
	if !ok || cur != feed.cursor() {
		t.Fatalf("post-concurrent-upgrade cursor=(%+v, %v), want (%+v, true)", cur, ok, feed.cursor())
	}
}

type recordingOnlineEmbedder struct {
	dims   int
	record func([]string)
}

func (r *recordingOnlineEmbedder) Dims() int { return r.dims }

func (r *recordingOnlineEmbedder) Encode(_ context.Context, texts []string) ([][]float32, error) {
	if r.record != nil {
		r.record(texts)
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = detVec(text, r.dims)
	}
	return out, nil
}

func TestOnlineAnswersEditNeverReturnsStaleTitleOrBody(t *testing.T) {
	chunker := &onlineAnswerChunker{}
	root := t.TempDir()
	feed := newOnlineAnswerFeed("epoch-meta")
	sharedText := "# Same\n\nalpha same_digest_body"
	feed.upsert("doc0001", "Old Title", "old body", sharedText)
	feed.upsert("doc0002", "Digest Edit Old", "alpha digest_edit_old", "# Digest Edit Old\n\nalpha digest_edit_old")
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}

	feed.upsert("doc0001", "New Title", "new body", sharedText)
	emb := &countingEmbedder{}
	answers, err := MatchOnlineAnswers(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32, func(idx *OnlineAnswerIndex) ([]string, error) {
		out := make([]string, idx.Len())
		for i := range out {
			out[i] = strings.TrimSuffix(idx.Chunk(i).Path, ".md")
		}
		return out, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if emb.encoded != 0 {
		t.Fatalf("same-digest metadata edit re-embedded %d docs, want 0", emb.encoded)
	}
	byID := map[string]OnlineAnswer{}
	for _, a := range answers {
		byID[a.ID] = a
	}
	if got := byID["doc0001"]; got.Title != "New Title" || got.Body != "new body" {
		t.Fatalf("same-digest metadata edit returned stale hydrated fields: %+v", got)
	}

	feed.upsert("doc0001", "Overlay Title", "overlay body", sharedText)
	feed.upsert("doc0002", "Digest Edit New", "alpha digest_edit_new", "# Digest Edit New\n\nalpha digest_edit_new")
	for i := range 33 {
		feed.upsert(fmt.Sprintf("ovr%04d", i), "Extra", "alpha extra", fmt.Sprintf("# Extra\n\nalpha extra %d", i))
	}
	overEmb := &countingEmbedder{}
	answers, err = MatchOnlineAnswers(t.Context(), overEmb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32, func(idx *OnlineAnswerIndex) ([]string, error) {
		out := make([]string, idx.Len())
		for i := range out {
			out[i] = strings.TrimSuffix(idx.Chunk(i).Path, ".md")
		}
		return out, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if overEmb.encoded != 0 {
		t.Fatalf("over-cap metadata+edit re-embedded %d docs, want 0", overEmb.encoded)
	}
	byID = map[string]OnlineAnswer{}
	for _, a := range answers {
		byID[a.ID] = a
	}
	if got := byID["doc0001"]; got.Title != "Overlay Title" || got.Body != "overlay body" {
		t.Fatalf("over-cap same-digest edit returned stale fields: %+v", got)
	}
	if stale, exists := byID["doc0002"]; exists {
		t.Fatalf("over-cap digest-changed edit leaked stale row: %+v", stale)
	}
}

func TestOnlineAnswersStoreIdentityMatchesV09656(t *testing.T) {
	chunker := &onlineAnswerChunker{}
	root := t.TempDir()
	const filter = `{"labels":["scope:durable"]}`
	const wantHash = "fdc1d783a7e6cd11408013b38dd50ca48b9b103347a741391130a407be8930e9"
	if got := onlineAnswerIdentity(filter, "test-model", chunker, 8); got != wantHash {
		t.Fatalf("onlineAnswerIdentity=%q want %q", got, wantHash)
	}
	wantPath := filepath.Join(root, "ccx", "answers-"+wantHash+".sqlite")
	if got := onlineAnswerPath(root, filter, "test-model", chunker, 8); got != wantPath {
		t.Fatalf("onlineAnswerPath=%q want %q", got, wantPath)
	}
}

func TestOnlineAnswersPropagatesSQLiteAndFeedErrors(t *testing.T) {
	chunker := &onlineAnswerChunker{}

	t.Run("corrupt sqlite file", func(t *testing.T) {
		feed, _ := onlineAnswerFixture(2)
		root := t.TempDir()
		dbPath := onlineAnswerPath(root, "", "test-model", chunker, 8)
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dbPath, []byte("not a sqlite database"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err == nil {
			t.Fatal("SyncOnlineAnswers swallowed corrupt sqlite error")
		}
		if _, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32); err == nil {
			t.Fatal("LoadOnlineAnswers swallowed corrupt sqlite error")
		}
		if _, err := MatchOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32, func(*OnlineAnswerIndex) ([]string, error) {
			return nil, nil
		}); err == nil {
			t.Fatal("MatchOnlineAnswers swallowed corrupt sqlite error")
		}
	})

	t.Run("read-only sqlite file on write", func(t *testing.T) {
		feed, _ := onlineAnswerFixture(2)
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		dbPath := onlineAnswerPath(root, "", "test-model", chunker, 8)
		if err := os.Chmod(dbPath, 0o400); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(dbPath, 0o600)
		})
		feed.upsert("readonly01", "RO", "alpha readonly", "# RO\n\nalpha readonly")
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err == nil {
			t.Fatal("SyncOnlineAnswers swallowed read-only sqlite error")
		}
		if _, err := MatchOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32, func(*OnlineAnswerIndex) ([]string, error) {
			return nil, nil
		}); err == nil {
			t.Fatal("MatchOnlineAnswers swallowed read-only sqlite error")
		}
	})

	t.Run("feed error on match", func(t *testing.T) {
		feed, _ := onlineAnswerFixture(2)
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		sentinel := errors.New("cc-notes feed failed")
		feed.setError(sentinel)
		if _, err := MatchOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32, func(*OnlineAnswerIndex) ([]string, error) {
			return nil, nil
		}); !errors.Is(err, sentinel) {
			t.Fatalf("MatchOnlineAnswers err=%v, want sentinel", err)
		}
	})
}
