# Path selection (`-g/--glob`), grep, find & path resolution

## `-g/--glob` rules

`-g/--glob` is the single path selector across `code grep`, `code symbol`,
`code replace`, `vcs diff`, `vcs show`, and `repo find` (where globs are
positionals). It is repeatable and ordered, accepting a file, a directory, or a
glob. There is no `--scope` or `--path` flag — passing either fails with
`unknown flag` and a hint naming `-g`.

```
ccx code grep "func New" -g "internal/**" -g "!*_test.go"   # subtree, minus tests
ccx code symbol Cap -g "internal/render/**"                 # was --scope internal/render
ccx vcs diff -g "internal/cli/ship.go"                      # one changed file
ccx repo find "*.go" "!vendor/**"                           # positional on find
```

The dialect is ripgrep's gitignore glob syntax (`MatchGlobs` applies the same
rules wherever ccx filters in Go):

- **Order decides:** last match wins; `!` excludes. Any include turns the set
  into a whitelist; an exclusion-only set keeps everything it does not exclude.
- **Slash changes the target:** a slash-less pattern (`*.go`) matches the
  basename at any depth; a slashed pattern (`internal/*.go`) matches the path
  (direct children only). On search ops the path is cwd-relative; on
  `vcs diff` and `vcs show` (which filter git's changed-file list instead of
  walking the tree), a slashed glob is **repo-root-relative** — run from a
  subdirectory, pass `-g 'pkg/sub/*.go'`, not `-g 'sub/*.go'`.
- **Filters within explicit paths:** `ccx code grep TODO cmd/main.go internal/cli/run.go -g "*.go"`
  applies `-g` to the explicit file operands too.
- **Bare directory means its subtree:** a metachar-free glob naming a real
  directory normalizes to `<dir>/**` (`-g internal` → `internal/**`). Raw
  ripgrep matches nothing against a bare directory; ccx diverges intentionally
  so `-g <dir>` is the drop-in for `--scope <dir>`.
- **Anchored globs escape ignore rules:** `-g '.venv/**/*.py'` searches an
  ignored tree because the literal path anchor becomes the search operand.
- **Mixed anchors drop the ignored tree:** the anchor is peeled only when
  *every* include shares it (ripgrep applies each `-g` under every operand, so
  peeling disjoint anchors would widen the search). Pairing
  `-g '.venv/**/*.py' -g '*.sh'` does not anchor, and `.venv` silently drops
  out. Put both extensions under one anchor (`-g '.venv/**/*.{py,sh}'`) or make
  two calls.

### Migrating from `--scope`

- `--scope D` → `-g D`
- `--scope D --glob G` → `-g 'D/**/G'` (slash-less `G`) or `-g 'D/G'` (slashed `G`)
- File-valued `--scope F` → positional `F` on `code grep`, or `-g F` on `vcs diff`/`vcs show`
- `code deps --scope` was unused and removed with no replacement.

## `ccx code grep`

```
ccx code grep <text> [paths...] [--regex] [-g GLOB]... [-i] [-w]
```

- **Literal-first with auto-regex:** if a literal pass returns zero matches and
  the pattern contains regex metacharacters that compile, ccx reruns as a regex
  and marks the header `(auto-regex)` — so `a|b` works without `--regex`.
- `--regex` forces regex from the start.
- `--regex`, `-i`, `-w`, and explicit file operands run on ripgrep; system
  `grep` fills in when `rg` is absent.

## `ccx repo find`

```
ccx repo find <glob...> [--budget N]
```

Positionals follow the same ordered gitignore dialect, bare-directory rule, and
anchored-glob ignore escape as `-g` (`ccx repo find internal` lists
`internal/**`; `ccx repo find '.venv/**/*.py'` lists ignored files). Output is
gitignore-honoring, skips VCS stores, sorts paths with per-file token counts,
and caps to `--budget` with a footer counting withheld rows and ignore-hidden
files. Use `ccx repo overview` rather than `"**/*"` to orient in a repo.

## `ccx code outline`, `search`, `symbol` & `locate`

- **`ccx code outline <file-or-dir>`:** ast-grep structural map for supported
  languages and any directory, markdown heading outline or honest head window
  otherwise; top-level by default (`--deep` expands members, `--section A-B`
  windows a file).
- **`ccx code search "<question>"` / `ccx code related`:** native in-process
  semantic engine (no external service; model weights download once into a
  local cache on first use). `--content` narrows the corpus (space-separated
  `code|docs|config|all`, default `code docs`), honored by CLI and MCP.
- **`ccx code symbol <name>`** (alias `ccx code grok`): terse location,
  signature, and doc with counts trailer; `--callers`, `--callees`, `--body`,
  `--full` expand layers; `--budget N` caps expanded cards.
- **`ccx repo locate <name>`:** resolves a sibling repo under `~/Code`, Go
  module in the module cache, or Python package (by import or dist name).
  Prints tab-separated `kind  path  version` rows (an installed Python package
  yields both its sibling `repo` row and installed `package` row). Exits 3 on
  no match.

## Extensionless path resolution

Across path-taking ops, a path missing its extension resolves to a unique
matching sibling and notes the substitution (`# note: pkg/events → pkg/events.py`).
Multiple candidates error listing them; zero candidates exit 3 cleanly.
