package index

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/yasyf/cc-context/internal/cache"
	"github.com/yasyf/cc-context/internal/semsearch"
	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

// embedBatchSize bounds one Encode call so a large repo does not frame its whole
// chunk corpus into WASM memory at once. model2vec is batch-invariant, so the
// split does not change any vector.
const embedBatchSize = 512

const maxChunkWorkers = 4

// Embedder embeds raw text into fixed-width L2-normalized vectors — the resident
// model2vec engine (internal/semsearch/embed) satisfies it.
type Embedder interface {
	Encode(ctx context.Context, texts []string) ([][]float32, error)
	Dims() int
}

// Index is a repo's loaded chunk corpus and its parallel embedding matrix:
// Vectors[i] embeds Chunks[i]. It is the input to the ranking stage; BM25For
// supplies the corpus BM25 over Chunks in the same order.
//
// A loaded Index reads its cache files in place: every chunk's Content and every
// Vectors row alias read-only mappings of them, shared with every process that
// loads the same index and never copied onto the heap. They stay valid until
// Close, so a caller that closes an Index clones any Content it keeps.
type Index struct {
	Root       string
	Chunks     []semsearch.Chunk
	Vectors    [][]float32
	BM25       *rank.BM25
	Reindexed  int // files re-embedded this Load; 0 means a fully warm cache hit
	TotalFiles int
	terms      *corpusTerms
	files      *mappedFiles
}

// Close unmaps the cache files a loaded Index reads in place. Neither the Index
// nor any Content or Vectors row read from it may be used afterwards. An Index
// assembled in memory has nothing to release.
func (idx *Index) Close() {
	idx.files.unmap()
}

// BM25For returns the corpus BM25 to rank query with. A loaded index reads only
// the query's terms' postings from its mapped cache; one assembled in memory
// returns its BM25, where nil makes rank rebuild it per call.
func (idx *Index) BM25For(query string) (*rank.BM25, error) {
	if idx.terms == nil {
		return idx.BM25, nil
	}
	return idx.terms.bm25(query)
}

// Load loads the repo's cached index or builds it, reusing unchanged files'
// chunks and vectors and re-embedding only changed ones — a port of semble's
// create_index_from_path incremental path. It fails loudly (never falls back to
// BM25-only) when the embedder is unavailable, and errors when the repo has no
// indexable file. The build holds a per-repo lock so concurrent callers do not
// race the cache.
func Load(ctx context.Context, emb Embedder, root string, content []ContentType, chunker Chunker, modelID string) (*Index, error) {
	root, err := ResolveRoot(root)
	if err != nil {
		return nil, err
	}
	if existingOnly(ctx) {
		return loadExisting(ctx, emb, root, content, chunker, modelID)
	}
	fi, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("stat repo %q: %w", root, err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("semsearch: %q is not a directory", root)
	}

	contentK := ContentKey(content)
	chunkerID := chunker.ID()
	vKey := variantKey(schemaVersion, modelID, contentK, chunkerID, emb.Dims())
	priorKeys := make([]string, len(priorSchemaVersions))
	for i, v := range priorSchemaVersions {
		priorKeys[i] = variantKey(v, modelID, contentK, chunkerID, emb.Dims())
	}
	dir, err := variantCacheDir(ctx, root, vKey)
	if err != nil {
		return nil, err
	}
	famDir, err := familyDir(ctx, root, vKey)
	if err != nil {
		return nil, err
	}
	exts := Extensions(content)

	ctx, leaveBand := withLoadBand(ctx)
	defer leaveBand()

	var idx *Index
	err = cache.WithLock(ctx, dir, "index", func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		prev := loadPersisted(dir, modelID, contentK, chunkerID, emb.Dims())
		if prev == nil {
			enterBackground(ctx)
		}
		base, trustMtime := prev, true
		var priors []string
		for _, k := range priorKeys {
			priors = append(priors, filepath.Join(filepath.Dir(dir), k))
		}
		priors = append(priors, movedIndexes(ctx, rootKey(root), append([]string{vKey}, priorKeys...)...)...)
		for i := 0; base == nil && i < len(priors); i++ {
			base = loadPersisted(priors[i], modelID, contentK, chunkerID, emb.Dims())
		}
		if base == nil {
			candidates := seedCandidates(ctx, root, dir, famDir, modelID, chunkerID, content, emb.Dims())
			seedDir, err := bestSeed(ctx, root, exts, candidates)
			if err != nil {
				return err
			}
			if seedDir != "" {
				base, trustMtime = loadSeed(seedDir, modelID, contentK, chunkerID, emb.Dims()), false
			}
		}
		defer func() {
			if idx == nil || base == nil || base.files != idx.files {
				base.unmap()
			}
		}()
		built, berr := build(ctx, emb, root, exts, chunker, base, trustMtime)
		if berr != nil {
			return berr
		}
		man := manifest{
			Schema:  schemaVersion,
			Model:   modelID,
			Content: contentK,
			Chunker: chunkerID,
			Dims:    emb.Dims(),
			Files:   built.files,
		}
		stored := !unchanged(built, prev)
		if stored {
			enterBackground(ctx)
			var segments []string
			if base != nil {
				segments = append(segments, base.manifest.Segments...)
			}
			if famDir != "" {
				segments = append(segments, familySegments(siblingIndexes(famDir, dir))...)
			}
			if err := store(ctx, dir, man, built.chunks, built.vectors, segments); err != nil {
				return err
			}
			if err := recordRoot(dir, root); err != nil {
				return err
			}
		}
		if famDir != "" {
			pointer := filepath.Join(famDir, filepath.Base(filepath.Dir(dir)))
			if stored || readPointer(pointer) != dir {
				if err := cache.Store(pointer, []byte(dir), 0o640); err != nil {
					return err
				}
			}
		}
		if err := touchLastUsed(dir); err != nil {
			return err
		}
		current := prev
		if stored {
			if current = loadPersisted(dir, modelID, contentK, chunkerID, emb.Dims()); current == nil {
				return fmt.Errorf("semsearch: reopen the index just stored in %s", dir)
			}
		}
		idx = &Index{
			Root:       root,
			Chunks:     current.chunks,
			Vectors:    current.vectors,
			Reindexed:  built.reindexed,
			TotalFiles: len(built.files),
			terms:      current.terms,
			files:      current.files,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// A build's peak and a warm load's decode buffers both dwarf the index left
	// behind; Go's scavenger would return those pages only over many minutes.
	debug.FreeOSMemory()
	return idx, nil
}

// ErrNoIndex is a Load under [WithExistingOnly] finding no usable index.
var ErrNoIndex = errors.New("semsearch: no usable index exists")

type existingOnlyKey struct{}

// WithExistingOnly has Load answer from the index root already has: it walks
// nothing, embeds nothing, writes only the last-used stamp, and returns
// [ErrNoIndex] when there is no usable index.
func WithExistingOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, existingOnlyKey{}, true)
}

func existingOnly(ctx context.Context) bool {
	only, _ := ctx.Value(existingOnlyKey{}).(bool)
	return only
}

// HasExisting reports whether root has an index in a readable schema for these
// parameters, leaving no cache directory behind when it does not. It needs no
// embedder, so it answers before a refusal would load the model.
func HasExisting(ctx context.Context, root string, content []ContentType, chunker Chunker, modelID string) (bool, error) {
	root, err := ResolveRoot(root)
	if err != nil {
		return false, err
	}
	base, err := semsearchDir(ctx)
	if err != nil {
		return false, err
	}
	dir := filepath.Join(base, rootKey(root))
	variants, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read index cache %q: %w", dir, err)
	}
	contentK, chunkerID := ContentKey(content), chunker.ID()
	for _, variant := range variants {
		man, err := readManifest(filepath.Join(dir, variant.Name()))
		if err == nil && slices.Contains(readableSchemas(), man.Schema) && man.Model == modelID && man.Content == contentK && man.Chunker == chunkerID {
			return true, nil
		}
	}
	return false, nil
}

func loadExisting(ctx context.Context, emb Embedder, root string, content []ContentType, chunker Chunker, modelID string) (*Index, error) {
	base, err := semsearchDir(ctx)
	if err != nil {
		return nil, err
	}
	contentK, chunkerID := ContentKey(content), chunker.ID()
	for _, schema := range readableSchemas() {
		dir := filepath.Join(base, rootKey(root), variantKey(schema, modelID, contentK, chunkerID, emb.Dims()))
		if !hasManifest(dir) {
			continue
		}
		var idx *Index
		err := cache.WithLock(ctx, dir, "index", func() error {
			current := loadPersisted(dir, modelID, contentK, chunkerID, emb.Dims())
			if current == nil {
				return nil
			}
			if err := touchLastUsed(dir); err != nil {
				current.unmap()
				return err
			}
			idx = &Index{
				Root:       root,
				Chunks:     current.chunks,
				Vectors:    current.vectors,
				TotalFiles: len(current.manifest.Files),
				terms:      current.terms,
				files:      current.files,
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if idx != nil {
			debug.FreeOSMemory()
			return idx, nil
		}
	}
	return nil, ErrNoIndex
}

func readableSchemas() []int {
	return append([]int{schemaVersion}, priorSchemaVersions...)
}

// unchanged reports whether built reproduces prev exactly, so rewriting the cache
// would only burn a whole-corpus marshal and a 200 MB+ rewrite to install identical
// bytes. Every file reused prev's chunks at a matching mtime, so equal file counts
// mean equal sets: a deletion shortens the list and an addition re-embeds.
func unchanged(built *buildResult, prev *persisted) bool {
	return prev != nil && built.reindexed == 0 && built.retimed == 0 && len(built.files) == len(prev.manifest.Files)
}

// buildResult is the assembled corpus plus its manifest.
type buildResult struct {
	chunks    []semsearch.Chunk
	vectors   [][]float32
	files     []fileManifest
	reindexed int
	retimed   int
}

// fileResult is one file's chunking outcome, filled concurrently and assembled
// in walk order.
type fileResult struct {
	rel    string
	mtime  int64
	hash   string
	valid  bool
	reuse  bool
	prev   fileManifest
	chunks []semsearch.Chunk
}

// build walks the repo, chunks changed files in parallel (reusing unchanged
// ones from prev), then embeds every new chunk in one serialized pass. prev is
// either this root's own index or a sibling worktree's; trustMtime is false for
// a sibling, whose mtimes say nothing about this checkout's files.
func build(ctx context.Context, emb Embedder, root string, exts []string, chunker Chunker, prev *persisted, trustMtime bool) (*buildResult, error) {
	paths, err := WalkFiles(ctx, root, exts)
	if err != nil {
		return nil, err
	}
	var prevEntries map[string]fileManifest
	if prev != nil {
		prevEntries = prev.entryByPath()
	}

	results := make([]fileResult, len(paths))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(min(runtime.NumCPU(), maxChunkWorkers))
	for i, abs := range paths {
		if gctx.Err() != nil {
			break
		}
		i, abs := i, abs
		g.Go(func() error {
			if gctx.Err() != nil {
				return gctx.Err()
			}
			results[i] = chunkFile(gctx, abs, root, chunker, prevEntries, trustMtime)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	res := &buildResult{}
	var toEmbed []string
	var toEmbedSlots []int
	for _, r := range results {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !r.valid {
			continue
		}
		start := len(res.chunks)
		if r.reuse {
			res.chunks = append(res.chunks, prev.chunks[r.prev.Start:r.prev.Start+r.prev.Count]...)
			res.vectors = append(res.vectors, prev.vectors[r.prev.Start:r.prev.Start+r.prev.Count]...)
			res.files = append(res.files, fileManifest{Path: r.rel, MtimeNs: r.mtime, Hash: r.hash, Start: start, Count: r.prev.Count})
			if r.mtime != r.prev.MtimeNs {
				res.retimed++
			}
			continue
		}
		for _, c := range r.chunks {
			toEmbedSlots = append(toEmbedSlots, len(res.vectors))
			res.vectors = append(res.vectors, nil)
			res.chunks = append(res.chunks, c)
			toEmbed = append(toEmbed, c.Content)
		}
		res.files = append(res.files, fileManifest{Path: r.rel, MtimeNs: r.mtime, Hash: r.hash, Start: start, Count: len(r.chunks)})
		res.reindexed++
	}

	if len(res.chunks) == 0 {
		return nil, fmt.Errorf("semsearch: no indexable files under %s", root)
	}
	results = nil

	if len(toEmbed) > 0 {
		embs, err := encodeAll(ctx, emb, toEmbed)
		if err != nil {
			return nil, err
		}
		for i, slot := range toEmbedSlots {
			res.vectors[slot] = embs[i]
		}
	}
	return res, nil
}

func seedCandidates(ctx context.Context, root, dir, famDir, modelID, chunkerID string, content []ContentType, dims int) []string {
	contentK := ContentKey(content)
	schemas := readableSchemas()
	repoDir := filepath.Dir(dir)
	var famRoot string
	if famDir != "" {
		famRoot = filepath.Dir(famDir)
	}
	seen := map[string]bool{filepath.Clean(dir): true}
	var candidates []string
	add := func(d string) {
		d = filepath.Clean(d)
		if seen[d] {
			return
		}
		seen[d] = true
		candidates = append(candidates, d)
	}
	for _, ck := range supersetContentKeys(content) {
		for _, schema := range schemas {
			k := variantKey(schema, modelID, ck, chunkerID, dims)
			if ck != contentK {
				if d := filepath.Join(repoDir, k); hasManifest(d) {
					add(d)
				}
				for _, moved := range movedIndexes(ctx, rootKey(root), k) {
					if hasManifest(moved) {
						add(moved)
					}
				}
			}
			if famRoot != "" {
				for _, sib := range siblingIndexes(filepath.Join(famRoot, k), dir) {
					add(sib)
				}
			}
		}
	}
	return candidates
}

// bestSeed picks the candidate index whose manifest shares the most file hashes
// with root's current tree, or "" when none shares any.
func bestSeed(ctx context.Context, root string, exts []string, candidates []string) (string, error) {
	if len(candidates) == 0 {
		return "", nil
	}
	hashes, err := hashTree(ctx, root, exts)
	if err != nil {
		return "", err
	}
	best, bestShared := "", 0
	for _, dir := range candidates {
		man, err := readManifest(dir)
		if err != nil {
			continue
		}
		shared := 0
		for _, f := range man.Files {
			if h, ok := hashes[f.Path]; ok && h == f.Hash {
				shared++
			}
		}
		if shared > bestShared {
			best, bestShared = dir, shared
		}
	}
	return best, nil
}

// hashTree hashes every indexable file under root by its repo-relative path.
func hashTree(ctx context.Context, root string, exts []string) (map[string]string, error) {
	paths, err := WalkFiles(ctx, root, exts)
	if err != nil {
		return nil, err
	}
	rels := make([]string, len(paths))
	hashes := make([]string, len(paths))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(min(runtime.NumCPU(), maxChunkWorkers))
	for i, abs := range paths {
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			fi, err := os.Stat(abs)
			if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxFileBytes {
				return nil
			}
			text, err := readFileText(abs)
			if err != nil {
				return nil
			}
			rel, err := filepath.Rel(root, abs)
			if err != nil {
				return nil
			}
			rels[i], hashes[i] = filepath.ToSlash(rel), contentHash(text)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(paths))
	for i, rel := range rels {
		if rel != "" {
			out[rel] = hashes[i]
		}
	}
	return out, nil
}

// chunkFile classifies one file and, when it is not a warm cache hit, reads and
// chunks it. A warm hit is a matching mtime (when trustMtime) or else a matching
// content hash. A read/stat error or a non-valid status marks the file skipped,
// mirroring semble's suppress(OSError).
func chunkFile(ctx context.Context, abs, root string, chunker Chunker, prevEntries map[string]fileManifest, trustMtime bool) fileResult {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return fileResult{}
	}
	rel = filepath.ToSlash(rel)
	fi, err := os.Stat(abs)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxFileBytes {
		return fileResult{}
	}
	mtime := fi.ModTime().UnixNano()

	prev, known := prevEntries[rel]
	if known && trustMtime && prev.MtimeNs == mtime {
		return fileResult{rel: rel, mtime: mtime, hash: prev.Hash, valid: true, reuse: true, prev: prev}
	}

	enterBackground(ctx)
	text, err := readFileText(abs)
	if err != nil || (fi.Size() < emptyFileBytes && strings.TrimSpace(text) == "") {
		return fileResult{}
	}
	hash := contentHash(text)
	if known && prev.Hash == hash {
		return fileResult{rel: rel, mtime: mtime, hash: hash, valid: true, reuse: true, prev: prev}
	}
	return fileResult{
		rel:    rel,
		mtime:  mtime,
		hash:   hash,
		valid:  true,
		chunks: chunker.ChunkFile(ctx, rel, DetectLanguage(rel), text),
	}
}

// encodeAll embeds texts in bounded batches on the serialized engine.
func encodeAll(ctx context.Context, emb Embedder, texts []string) ([][]float32, error) {
	out := make([][]float32, 0, len(texts))
	for i := 0; i < len(texts); i += embedBatchSize {
		end := min(i+embedBatchSize, len(texts))
		vecs, err := emb.Encode(ctx, texts[i:end])
		if err != nil {
			return nil, fmt.Errorf("embed chunks: %w", err)
		}
		out = append(out, vecs...)
	}
	return out, nil
}
