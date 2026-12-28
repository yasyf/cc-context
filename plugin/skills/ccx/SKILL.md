---
name: ccx
description: >-
  Read code, find symbols, search a codebase, review diffs, edit a span in place,
  outline and search web pages, and compose multi-call pipelines with token-bounded
  outputs instead of raw file reads or whole-page fetches. Use whenever you need
  codebase context: reading a file, locating a symbol
  or definition, searching code by intent or text, listing files, reviewing changes,
  editing a line range you already have an anchor for, re-encoding a command's
  JSON output, or chaining tool calls and keeping only the distilled result — and
  whenever you need web content: reading or fetching a web page or docs URL, or
  asking a question of a page. Triggers
  on "read this file", "where is X", "find the Y function", "how does Z work",
  "search the code for", "show me the diff", "what calls this", "change line N",
  "replace this span", "filter this output", "for each file", "combine results
  from", "fetch this page", "read these docs", "what does the page say about X",
  or running any command that emits JSON.
  Reach for ccx before Read, cat, sed, grep, git diff, ls -R, find, WebFetch, or a
  curl page dump, since the guard hooks rewrite or flag those on anything token-heavy.
---

# ccx — compact codebase context

`ccx` answers targeted codebase, VCS, and web questions with token-bounded,
line-numbered output that reports overflow explicitly rather than silently
truncating. The capt-hook guard pack rewrites mappable token-heavy primitives
(`sed -n`, bare `cat`, `ls -R`, `find`, literal `grep`, `curl`/`wget` page
dumps) to `ccx` and warns once on raw fallbacks. Never pipe `ccx` output
through `| head` or `| tail` — raise `--budget`, narrow with `--section`/`-g`,
or compose in `ccx exec`.

**Boundary for complete sets:** bounded views optimize for precision, not
exhaustiveness. When the deliverable must be a complete set ("every subclass of
X", "every importer of Y"), use LSP (`findReferences`, `goToImplementation`)
and verify candidates by reading them (`--section` or `--full`), or spawn
`cc-context:enumerator`.

**MCP callers:** before calling ccx through its MCP tools, or to check whether
a command is CLI-only, read [reference/surfaces.md](reference/surfaces.md).

## Core workflow

### Orient & find

```
ccx repo overview                                          # map an unfamiliar repo
ccx code search "how requests get authenticated"           # semantic search (--content "code docs config|all")
ccx code symbol authenticate                               # alias: grok; expand with --callers/--callees/--body/--full
ccx code grep "RATE_LIMIT" -g "internal/**" -g "!*_test.go"  # literal-first with auto-regex; -i, -w, --regex
ccx repo find "internal/**/*.go" "!vendor/**"              # gitignore-honoring file list with token counts
ccx repo locate github.com/spf13/cobra                     # sibling repo, Go module, or Python package (exit 3 miss)
```

`-g/--glob` is the single path selector across `code grep`, `code symbol`,
`code replace`, `vcs diff`, `vcs show`, and `repo find` (positional). Bare
directory names (`-g internal`) match their subtree; anchored globs
(`-g '.venv/**/*.py'`) escape ignore rules. See [reference/globs.md](reference/globs.md)
for `-g` precedence, mixed-anchor caveats, `--scope` migration, auto-regex, and
extensionless path resolution.

### Outline, read & edit

```
ccx code outline internal/router/router.go                 # structural map with L15#k2fa anchors (--deep, --section A-B)
ccx code read internal/router/router.go --section 40-95#k2fa  # anchored span, line range, or markdown heading
ccx code read internal/router/router.go --full             # whole file, bypassing budget
ccx code edit internal/router/router.go --at 40-43#k2fa --content '...'  # hash-verified write (--content -, --delete)
ccx code edit internal/router/router.go --match 'return lookup(p)' --content '...'  # byte-exact match (--at scopes, --all)
```

Before reading several paths under one `--budget`, when a `code edit` anchor
moves, vanishes, or is ambiguous, when citing `path:line#hash` in durable prose,
or when output reports withheld content, read [reference/read-edit.md](reference/read-edit.md).

### VCS, web, compose & format

- **VCS (diffs, shipping, stacks, PRs, GitHub gateway, cleanup):**
  `ccx vcs diff [ref] [paths...]`, `ccx vcs show [ref]`,
  `ccx vcs history <path> [-n N]`, `ccx vcs ship -m "<msg>" [paths...]`,
  `ccx vcs hunks`, `ccx vcs reviews`, `ccx vcs info`/`status`/`guidelines`,
  `ccx vcs pr view|status|watch|state|recreate`, `ccx vcs gh -- <gh args>`,
  `ccx vcs job-log <id>`, `ccx vcs stack …`, `ccx vcs worktree …`,
  `ccx vcs cleanup …`. Full reference: [reference/vcs.md](reference/vcs.md).
- **Web pages:** `ccx web outline <url>`, `ccx web read <url> --section <ref>`,
  `ccx web search <url> "<question>"` (`--refresh`, `--full`). Full reference:
  [reference/web.md](reference/web.md).
- **Compose & JSON re-encoding:** `ccx exec '<python>'` (`--list-tools` once
  per session) runs multi-call pipelines in a sandbox returning only the
  distilled value; `ccx format -- <cmd>` (or pipe) emits the leanest accurate
  encoding for JSON/NDJSON. Full reference: [reference/exec.md](reference/exec.md).
- **Session documents:** `ccx session docs [<session-id>] [--json]` (MCP:
  `list_created_documents`) lists every markdown file a Claude session wrote,
  newest first, from captain-hook session state.

## Reader subagents

Before spawning or choosing a `cc-context:<name>` reader agent, or overriding
its model, read [reference/agents.md](reference/agents.md).

## Reference files

- [reference/globs.md](reference/globs.md) — `-g/--glob` rules, `--scope` migration, `code grep` auto-regex, `repo find`, extensionless path resolution
- [reference/vcs.md](reference/vcs.md) — `ship`, `hunks`, `reviews`, `info`/`status`/`guidelines`, `pr`, `gh` gateway & quotas, `stack` workspaces & rebase, `worktree`, `cleanup`
- [reference/web.md](reference/web.md) — `ccx web` outline/read/search, hybrid BM25 + WASM embeddings, rendered-fetch escalation, caching
- [reference/exec.md](reference/exec.md) — `ccx exec` sandbox & MCP reflection, `sh()`, `ccx format` shape classifier
- [reference/surfaces.md](reference/surfaces.md) — MCP tool names and CLI-only commands
- [reference/read-edit.md](reference/read-edit.md) — multi-path budgets, `code edit` anchor verification, anchor and budget guarantees
- [reference/agents.md](reference/agents.md) — the six read-only `cc-context:<name>` reader subagents and their default model
