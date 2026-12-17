// Package locate resolves a name to on-disk paths across sibling workspace
// repos, Go modules, and Python packages.
package locate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	gitconfig "github.com/go-git/go-git/v5/plumbing/format/config"

	"github.com/yasyf/cc-context/internal/ghremote"
	"github.com/yasyf/cc-context/internal/gitdir"
	"github.com/yasyf/cc-context/internal/render"
)

// Kind labels the resolver a Result came from.
type Kind string

const (
	// KindRepo is a sibling repository under the workspace root.
	KindRepo Kind = "repo"
	// KindGoModule is a Go module resolved via the build context or module cache.
	KindGoModule Kind = "gomod"
	// KindPackage is a Python package resolved via importlib.
	KindPackage Kind = "package"
)

// substringCap bounds the case-insensitive fallback matches a workspace search
// returns when no directory name matches exactly.
const substringCap = 10

// cacheVersions bounds how many module-cache versions the Go resolver reports.
const cacheVersions = 3

// pythonProbe prints "<path>\t<version>" for the package named by its argument —
// the package directory for a package, otherwise the module's spec origin, and
// the installed distribution version when known. It prints an empty line when the
// package does not resolve.
const pythonProbe = `import importlib.util, importlib.metadata as md, sys
name = sys.argv[1]
mod = name.replace('-', '_')
spec = importlib.util.find_spec(mod)
if spec is None:
    print('')
    sys.exit()
locs = spec.submodule_search_locations
path = locs[0] if locs else spec.origin
version = ''
for candidate in (name, mod):
    try:
        version = md.version(candidate)
        break
    except md.PackageNotFoundError:
        pass
print(path + '\t' + version)`

// Result is a single resolved on-disk location for a queried name.
type Result struct {
	Kind    Kind
	Path    string
	Version string
}

// Locate resolves name across the workspace repos, Go modules, and Python
// packages, returning every distinct on-disk hit in resolver order. Expected
// misses — an absent workspace, a name that is not a dependency, a missing
// python3 — contribute no results and are not errors; only an unexpected
// filesystem failure reading the workspace is returned.
func Locate(ctx context.Context, name, workspace string) ([]Result, error) {
	repos, err := resolveWorkspace(workspace, name)
	if err != nil {
		return nil, err
	}

	results := repos
	results = append(results, resolveGoModule(ctx, name)...)
	results = append(results, resolvePython(ctx, name)...)
	return dedupe(results), nil
}

// resolveWorkspace matches name (or owner/name) against the immediate children
// of the workspace root in priority order: verified exact origin match (preferring
// exact/normalized directory name, then renamed/worktree checkouts), unverified
// exact/normalized directory match (only when no owner was supplied), then up to
// substringCap non-archived substring matches. Probe errors on git checkouts are
// skipped rather than treated as verified.
func resolveWorkspace(workspace, name string) ([]Result, error) {
	entries, err := os.ReadDir(workspace)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read workspace %q: %w", workspace, err)
	}

	reqOwner, reqRepo := parseQuery(name)
	needle := normalize(reqRepo)
	wantArchive := isArchiveName(needle)

	var (
		exactOriginDir     string
		exactOriginNormDir string
		exactOriginOther   []Result
		exactDir           string
		exactNormDir       string
		subMatches         []Result
	)

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(workspace, e.Name())
		orig := readOrigin(path)
		if orig.kind == originError {
			continue
		}
		dirNorm := normalize(e.Name())
		if orig.kind == originRepo {
			if reqOwner != "" && !strings.EqualFold(orig.owner, reqOwner) {
				continue
			}
			origNorm := normalize(orig.repo)
			if origNorm == needle {
				switch {
				case e.Name() == reqRepo && exactOriginDir == "":
					exactOriginDir = path
				case dirNorm == needle && exactOriginNormDir == "":
					exactOriginNormDir = path
				case len(exactOriginOther) < substringCap:
					exactOriginOther = append(exactOriginOther, Result{Kind: KindRepo, Path: path})
				}
				continue
			}
			if !strings.Contains(origNorm, needle) || dirNorm == needle || (!wantArchive && isArchiveName(origNorm)) {
				continue
			}
			if len(subMatches) < substringCap {
				subMatches = append(subMatches, Result{Kind: KindRepo, Path: path})
			}
			continue
		}
		if reqOwner != "" {
			continue
		}
		switch {
		case e.Name() == reqRepo && exactDir == "":
			exactDir = path
		case dirNorm == needle && exactNormDir == "":
			exactNormDir = path
		case strings.Contains(dirNorm, needle) && (wantArchive || !isArchiveName(dirNorm)) && len(subMatches) < substringCap:
			subMatches = append(subMatches, Result{Kind: KindRepo, Path: path})
		}
	}

	switch {
	case exactOriginDir != "":
		return []Result{{Kind: KindRepo, Path: exactOriginDir}}, nil
	case exactOriginNormDir != "":
		return []Result{{Kind: KindRepo, Path: exactOriginNormDir}}, nil
	case len(exactOriginOther) > 0:
		return exactOriginOther, nil
	case exactDir != "":
		return []Result{{Kind: KindRepo, Path: exactDir}}, nil
	case exactNormDir != "":
		return []Result{{Kind: KindRepo, Path: exactNormDir}}, nil
	default:
		return subMatches, nil
	}
}

type originKind int

const (
	originNone originKind = iota
	originRepo
	originError
)

type repoOrigin struct {
	kind  originKind
	owner string
	repo  string
}

func parseQuery(name string) (owner, repo string) {
	if o, r, ok := strings.Cut(name, "/"); ok && o != "" && r != "" && !strings.Contains(r, "/") {
		return o, r
	}
	return "", name
}

func isArchiveName(norm string) bool {
	for part := range strings.SplitSeq(norm, "_") {
		if part == "archive" || part == "archived" {
			return true
		}
	}
	return false
}

func readOrigin(dir string) repoOrigin {
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return repoOrigin{kind: originNone}
		}
		return repoOrigin{kind: originError}
	}
	gitDir := gitdir.Dir(dir)
	commonDir := gitdir.CommonDir(dir)
	if gitDir == "" || commonDir == "" {
		return repoOrigin{kind: originError}
	}
	if filepath.Clean(gitDir) != filepath.Clean(commonDir) {
		url, found, err := readConfigOriginURL(filepath.Join(gitDir, "config.worktree"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return repoOrigin{kind: originError}
		}
		if found {
			return parseOriginURL(url)
		}
	}
	url, found, err := readConfigOriginURL(filepath.Join(commonDir, "config"))
	if err != nil {
		return repoOrigin{kind: originError}
	}
	if !found {
		return repoOrigin{kind: originNone}
	}
	return parseOriginURL(url)
}

func readConfigOriginURL(path string) (string, bool, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path is a workspace checkout's git config
	if err != nil {
		return "", false, err
	}
	cfg := gitconfig.New()
	if err := gitconfig.NewDecoder(bytes.NewReader(data)).Decode(cfg); err != nil {
		return "", false, err
	}
	if !cfg.HasSection("remote") {
		return "", false, nil
	}
	sec := cfg.Section("remote")
	if !sec.HasSubsection("origin") {
		return "", false, nil
	}
	if urls := sec.Subsection("origin").OptionAll("url"); len(urls) > 0 {
		if url := strings.TrimSpace(urls[0]); url != "" {
			return url, true, nil
		}
	}
	return "", false, nil
}

func parseOriginURL(raw string) repoOrigin {
	owner, repo, ok := ghremote.Repo(raw)
	if !ok {
		return repoOrigin{kind: originNone}
	}
	return repoOrigin{kind: originRepo, owner: owner, repo: repo}
}

// normalize folds a name to its PEP 503-flavored form: lowercased with '-' and
// '.' mapped to '_', so hyphen, dot, and underscore spellings compare equal.
func normalize(name string) string {
	return strings.NewReplacer("-", "_", ".", "_").Replace(strings.ToLower(name))
}

// resolveGoModule resolves name as a Go module: the build context's own view via
// `go list -m`, then the newest module-cache versions under GOMODCACHE. Both are
// best-effort — a name that is no module, or an absent go toolchain, yields no
// results rather than an error.
func resolveGoModule(ctx context.Context, name string) []Result {
	var results []Result
	if r, ok := goListModule(ctx, name); ok {
		results = append(results, r)
	}
	return append(results, goModCacheVersions(ctx, name)...)
}

// goListModule reports name's directory and version in the current module
// context. A nonzero exit means name is not a module here — a miss, not an error.
func goListModule(ctx context.Context, name string) (Result, bool) {
	out, err := render.RunCLI(ctx, render.Ambient, "go", []string{"list", "-m", "-f", "{{.Dir}}@{{.Version}}", name})
	if err != nil {
		return Result{}, false
	}
	line := strings.TrimSpace(out)
	at := strings.LastIndexByte(line, '@')
	if at < 0 {
		return Result{}, false
	}
	dir := line[:at]
	if dir == "" {
		return Result{}, false
	}
	return Result{Kind: KindGoModule, Path: dir, Version: line[at+1:]}, true
}

// goModCacheVersions globs the encoded module path under GOMODCACHE and returns
// the cacheVersions newest downloaded versions, newest first.
func goModCacheVersions(ctx context.Context, name string) []Result {
	out, err := render.RunCLI(ctx, render.Ambient, "go", []string{"env", "GOMODCACHE"})
	if err != nil {
		return nil
	}
	cache := strings.TrimSpace(out)
	if cache == "" {
		return nil
	}

	matches, err := filepath.Glob(filepath.Join(cache, encodeModulePath(name)) + "@*")
	if err != nil {
		return nil
	}
	sort.Slice(matches, func(i, j int) bool {
		return compareVersions(versionOf(matches[i]), versionOf(matches[j])) > 0
	})
	if len(matches) > cacheVersions {
		matches = matches[:cacheVersions]
	}

	results := make([]Result, 0, len(matches))
	for _, m := range matches {
		results = append(results, Result{Kind: KindGoModule, Path: m, Version: versionOf(m)})
	}
	return results
}

// resolvePython resolves name to its installed package directory (or module
// origin) and distribution version via a python3 probe. An absent interpreter or
// an unresolvable package contributes nothing.
func resolvePython(ctx context.Context, name string) []Result {
	python := pythonInterpreter(ctx)
	if python == "" {
		return nil
	}
	out, err := render.RunCLI(ctx, render.Ambient, python, []string{"-c", pythonProbe, name})
	if err != nil {
		return nil
	}
	line := strings.TrimSpace(out)
	if line == "" {
		return nil
	}
	path, version, _ := strings.Cut(line, "\t")
	if path == "" {
		return nil
	}
	return []Result{{Kind: KindPackage, Path: path, Version: version}}
}

// pythonInterpreter picks the python3 to probe: an active virtualenv's
// interpreter, then a project-local ./.venv, then PATH. It returns "" when none
// is available.
func pythonInterpreter(ctx context.Context) string {
	var candidates []string
	if venv := render.Getenv(ctx, "VIRTUAL_ENV"); venv != "" {
		candidates = append(candidates, filepath.Join(venv, "bin", "python3"))
	}
	candidates = append(candidates, filepath.Join(".venv", "bin", "python3"))
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() { //nolint:gosec // CLI stats user-supplied candidate paths by design
			return c
		}
	}
	if p := render.LookPath(ctx, "python3"); p != "" {
		return p
	}
	return ""
}

// encodeModulePath applies Go's module-cache case encoding: every uppercase
// letter becomes an exclamation mark followed by its lowercase form.
func encodeModulePath(mod string) string {
	var b strings.Builder
	for _, r := range mod {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			b.WriteRune(r + ('a' - 'A'))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// versionOf returns the version segment of a module-cache path (the text after
// the final '@').
func versionOf(path string) string {
	if at := strings.LastIndexByte(path, '@'); at >= 0 {
		return path[at+1:]
	}
	return ""
}

// compareVersions orders two Go module version strings, returning a negative,
// zero, or positive result as a is older than, equal to, or newer than b. It
// compares the leading dotted numeric core numerically and treats a release as
// newer than any prerelease of the same core.
func compareVersions(a, b string) int {
	ac, apre := splitVersion(a)
	bc, bpre := splitVersion(b)
	for i := 0; i < len(ac) || i < len(bc); i++ {
		var an, bn int
		if i < len(ac) {
			an = ac[i]
		}
		if i < len(bc) {
			bn = bc[i]
		}
		if an != bn {
			return an - bn
		}
	}
	switch {
	case apre == bpre:
		return 0
	case apre == "":
		return 1
	case bpre == "":
		return -1
	case apre < bpre:
		return -1
	default:
		return 1
	}
}

// splitVersion parses a Go module version into its dotted numeric core and its
// prerelease suffix, dropping any build metadata.
func splitVersion(v string) ([]int, string) {
	v = strings.TrimPrefix(v, "v")
	if plus := strings.IndexByte(v, '+'); plus >= 0 {
		v = v[:plus]
	}
	core, pre := v, ""
	if dash := strings.IndexByte(v, '-'); dash >= 0 {
		core, pre = v[:dash], v[dash+1:]
	}
	parts := strings.Split(core, ".")
	nums := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			break
		}
		nums = append(nums, n)
	}
	return nums, pre
}

// dedupe drops results whose (kind, path) pair was already seen, preserving
// order. Keying on kind as well as path keeps a repo row and a package row that
// resolve to the same directory — an editable install — both alive, while still
// collapsing the go list / module-cache duplicate that shares a kind and path.
func dedupe(in []Result) []Result {
	type key struct {
		kind Kind
		path string
	}
	seen := make(map[key]struct{}, len(in))
	out := make([]Result, 0, len(in))
	for _, r := range in {
		k := key{r.Kind, r.Path}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, r)
	}
	return out
}
