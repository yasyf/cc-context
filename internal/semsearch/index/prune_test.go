package index

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yasyf/cc-context/internal/render"
)

func TestPruneDeletesGoneAndIdleCaches(t *testing.T) {
	t.Parallel()
	ctx := render.WithEnv(t.Context(), "CLAUDE_PLUGIN_DATA="+t.TempDir())
	emb := &countingEmbedder{}
	repos := map[string]string{"gone": writeIndexRepo(t), "idle": writeIndexRepo(t), "live": writeIndexRepo(t)}
	cacheDirs := map[string]string{}
	for name, repo := range repos {
		if _, err := Load(ctx, emb, repo, []ContentType{ContentCode}, DefaultChunker(), "model-x"); err != nil {
			t.Fatalf("Load %s: %v", name, err)
		}
		dir, err := CacheDir(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		cacheDirs[name] = dir
	}
	unversioned := filepath.Join(cacheDirs["live"], manifestFile)
	if err := os.WriteFile(unversioned, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(repos["gone"]); err != nil {
		t.Fatal(err)
	}
	idleVariants, err := filepath.Glob(filepath.Join(cacheDirs["idle"], "*", lastUsedFile))
	if err != nil || len(idleVariants) != 1 {
		t.Fatalf("idle last_used files = %v, %v", idleVariants, err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(idleVariants[0], old, old); err != nil {
		t.Fatal(err)
	}

	if err := Prune(ctx, 24*time.Hour); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if _, err := os.Stat(unversioned); !os.IsNotExist(err) {
		t.Errorf("unversioned manifest beside the live variants survived Prune: %v", err)
	}
	for name, want := range map[string]bool{"gone": false, "idle": false, "live": true} {
		manifests, err := filepath.Glob(filepath.Join(cacheDirs[name], "*", manifestFile))
		if err != nil {
			t.Fatal(err)
		}
		if got := len(manifests) > 0; got != want {
			t.Errorf("%s index kept = %t, want %t", name, got, want)
		}
	}
}

func TestPruneKeepsNewestSeedPerFamilyAndVariant(t *testing.T) {
	t.Parallel()
	main := filepath.Join(t.TempDir(), "main")
	if err := os.MkdirAll(filepath.Join(main, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	writeIndexFiles(t, main)
	older := addLinkedWorktree(t, main, "older")
	newer := addLinkedWorktree(t, main, "newer")
	fresh := addLinkedWorktree(t, main, "fresh")
	updatedA := "package a\n\nfunc Alpha() string { return \"newer alpha\" }\n"
	for _, repo := range []string{newer, fresh} {
		if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte(updatedA), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ctx := render.WithEnv(t.Context(), "CLAUDE_PLUGIN_DATA="+t.TempDir(), cacheEnv+"=")
	emb := &countingEmbedder{}
	code := []ContentType{ContentCode}
	both := []ContentType{ContentCode, ContentDocs}
	for _, step := range []struct {
		repo    string
		content []ContentType
	}{
		{older, code},
		{older, both},
		{newer, code},
	} {
		if _, err := Load(ctx, emb, step.repo, step.content, DefaultChunker(), "model-x"); err != nil {
			t.Fatalf("Load %s %v: %v", step.repo, step.content, err)
		}
	}

	variantDirFor := func(repo string, content []ContentType) string {
		t.Helper()
		dir, err := CacheDir(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, variantKey(schemaVersion, "model-x", ContentKey(content), DefaultChunker().ID(), emb.Dims()))
	}
	olderCodeDir := variantDirFor(older, code)
	olderBothDir := variantDirFor(older, both)
	newerCodeDir := variantDirFor(newer, code)

	now := time.Now()
	oldTime := now.Add(-48 * time.Hour)
	newerTime := now.Add(-36 * time.Hour)
	for _, stamp := range []struct {
		path string
		at   time.Time
	}{
		{filepath.Join(olderCodeDir, manifestFile), oldTime},
		{filepath.Join(olderBothDir, manifestFile), oldTime},
		{filepath.Join(newerCodeDir, manifestFile), newerTime},
		{filepath.Join(olderCodeDir, lastUsedFile), oldTime},
		{filepath.Join(olderBothDir, lastUsedFile), oldTime},
		{filepath.Join(newerCodeDir, lastUsedFile), newerTime},
	} {
		if err := os.Chtimes(stamp.path, stamp.at, stamp.at); err != nil {
			t.Fatal(err)
		}
	}
	for _, repo := range []string{older, newer} {
		if err := os.RemoveAll(repo); err != nil {
			t.Fatal(err)
		}
	}

	if err := Prune(ctx, 24*time.Hour); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	for _, check := range []struct {
		name string
		dir  string
		want bool
	}{
		{"older code", olderCodeDir, false},
		{"newer code", newerCodeDir, true},
		{"older code,docs", olderBothDir, true},
	} {
		if got := hasManifest(check.dir); got != check.want {
			t.Errorf("%s manifest kept = %t, want %t", check.name, got, check.want)
		}
	}

	emb.encoded = 0
	idx, err := Load(ctx, emb, fresh, code, DefaultChunker(), "model-x")
	if err != nil {
		t.Fatalf("fresh Load after Prune: %v", err)
	}
	if idx.Reindexed != 0 || emb.encoded != 0 {
		t.Errorf("fresh Load reindexed %d files and embedded %d texts, want 0 and 0 (seeded from preserved family index)", idx.Reindexed, emb.encoded)
	}
}
