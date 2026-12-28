# VCS commands, shipping, stacks, PRs & workspace cleanup

## Diff, show & history

```
ccx vcs diff            # uncommitted changes (structural, jj-aware)
ccx vcs diff staged
ccx vcs diff main       # against a ref
ccx vcs diff a.go b.go  # path-scoped, one shared budget
ccx vcs diff main a.go  # ref then paths; after -- every arg is a path
ccx vcs show [ref]      # message + structural per-file diff (default @-/HEAD)
ccx vcs history <path> [-n N]  # per-commit sha · date · subject + changed symbols
```

For exact line-level hunks, use `git diff -- <file>`. `-g/--glob` filters
`vcs diff` and `vcs show` with repo-root-relative slashed paths.

## `ccx vcs ship` & `ccx vcs hunks`

```
ccx vcs ship -m "fix: budget overflow marker"                  # commit + push + watch CI
ccx vcs ship -m "fix: route" internal/cli xs.md                # path-scoped commit
ccx vcs hunks [paths...]                                       # list pending hunks as file:A-B#hash
ccx vcs ship -m "fix: x" --skip-hunk f.go:530-536#k2fa f.go    # partial-file commit (--only-hunk also supported)
ccx vcs ship -m "wip" --no-push                                # commit only, skip push & CI
ccx vcs ship --amend                                           # fold working copy into parent
ccx vcs ship --amend -m "fix: x"                               # reword tip & push (works on clean tree)
ccx vcs ship -m "spike" --branch me/probe                      # target named branch (jj alias: --bookmark)
ccx vcs ship -m "feat: x" --new-branch --pr-title "Add X" --pr-body-file body.md
ccx vcs ship --new-branch --pr-title "Add X" --pr-body-file body.md  # -m derived from PR title/body
ccx vcs ship --pr-title "Add X" --pr-body-file body.md         # already committed: push/submit only
ccx vcs ship -m "fix: x" --budget 0                            # uncapped failure-log excerpt
```

### Commit scoping & targeting

- **Path and hunk scoping:** trailing paths commit only those files, leaving
  concurrent edits untouched. `--skip-hunk <ref>` and `--only-hunk <ref>`
  (repeatable, using `file:A-B#hash` refs from `ccx vcs hunks`) commit partial
  files through jj's diff-editor protocol or a git temp index without rewriting
  the file on disk; empty selections or drifted refs refuse before mutating.
- **Branch targeting** resolves before any mutation and reports `branch <name>`
  or `created <name>`:
  - Non-trunk branch/bookmark: appends to it.
  - Trunk: appends in your own repos; starts a branch named from the slugified
    commit subject (excluding `Claude-Session-Id`) when GitHub positively says
    the repo is someone else's. Stack lanes (`github-stack`, `gt`) always
    branch off trunk.
  - Ambiguous trunk refuses. Detached HEAD refuses unless `--branch <name>`
    names an existing local branch (typically held by another worktree), in
    which case ship commits at HEAD, pushes under `ccx vcs push`'s lease,
    leaves the other local ref/worktree untouched, and marks it stale.
  - Explicit flags: `--branch <name>` (jj `--bookmark`),
    `--new-branch[=<name>]` (deprecated `--create`; use `--` to keep
    positionals as paths after a bare `--new-branch`; a name colliding with an
    on-disk path refuses), `--append`, `--allow-trunk`.
- **Already-committed branches & `--no-commit`:** if there is nothing left to
  commit on a branch with commits ahead of trunk (clean tree or clean scoped
  paths), ship skips the commit and continues to track/push/PR (`nothing to
  commit — shipping as --no-commit`, noting an unused `-m`; use `--amend -m` to
  reword). Explicit `--no-commit` takes no paths, refuses modified tracked
  files, leaves git untracked files alone (`left untracked: <paths>`), and
  refuses a branch level with trunk (`nothing to commit`).
- **Pre-commit hooks (`prek`):** runs once before committing. Auto-fixes fold
  into the commit; hook findings report without blocking (CI grades the push).
  A `golangci-lint` hook with no verdict (lock/timeout/load failure), a failed
  `public-names` check, or a failed `public-pr-body` check over
  `--pr-body-file` stops ship before any mutation. Hooked commits pass
  `--no-verify` to git so `pre-commit` does not double-run through prek's
  unstaged-stash path; hunk-scoped ships report `hooks hunk-skip`. `--no-verify`
  skips hook gates; `--yolo` implies `--no-verify` and skips ccx's own guards
  (never git/gt refusals).
- **Remote races (git/jj):** fetches and rebases onto the target (autostashing
  uncommitted work on plain git), rolling back on conflict, and retries a push
  race up to 3 attempts (except rejected `--amend`, which refuses rather than
  overwriting concurrent work). On plain git, a HEAD that rewrote
  `origin/<branch>` refuses naming `ccx vcs push`; on jj outside `--amend`, a
  bookmark whose remote head `@-` dropped refuses naming
  `jj git push --bookmark`.

### Stack lanes (`github-stack` and legacy `gt`)

- **Provider selection:** branch membership in `<git-common-dir>/gh-stack`
  (schema v1) takes precedence; existing Graphite-tracked branches stay on
  legacy Graphite until converted; `git config ccx.stack github|graphite`
  chooses the backend for new/untracked stacks (new `stack new` prefers native
  GitHub). `--no-stack` bypasses both stack lanes; `--no-gt` bypasses legacy
  Graphite only while keeping native GitHub stacks active.
- **Queue provider:** `git config ccx.queue trunk|github|none` (legacy Graphite
  defaults to Graphite; Trunk reads `TRUNK_MERGE_API_KEY`).
- **Graphite gates:** a `.git/.graphite_repo_config` (via git common dir) makes
  the `gt` lane a candidate even in colocated jj repos, subject to three
  pre-mutation gates that each demote to jj/git (`lane <kind> (<reason>)`):
  1. `ccx.nogt` set in git config,
  2. GitHub positively says the repo is someone else's,
  3. Cached Graphite reachability probe (yes: 1d, no: 1h, timeout/unreachable:
     1m — unreachable demotes).
- **Stack-only flags** (refused up front on plain git/jj): `--tip-only`,
  `--restack`, `--landed`, `--new-pr`, `--all-lanes`, `--include`.
- **Legacy `gt` submit mechanics:** commits via `gt create`/`gt modify -c`/
  `--amend` (adopting untracked branches with `gt track -f --parent <branch>`,
  refusing a parent already in remote trunk and pointing to `ccx vcs prune`).
  Pushes via Graphite's HTTP API (`internal/gtapi`) with one atomic multi-ref
  force-with-lease push + bottom-up submit anchored on a single fetch of
  `origin/<trunk>` (never moving local trunk). Branches already in remote trunk
  are skipped; a tip already in remote trunk refuses pointing to
  `ccx vcs prune` (which reparents forgotten rows onto the first surviving
  ancestor with trunk as floor).
- **Isolated restacking & multi-worktree safety:**
  - When a branch needs restack or its base is off fetched trunk, pushing ship
    runs isolated stack rebase after committing (`restacked in isolation`). A
    trunk-based branch stays on its trunk commit while cleanly merging unless
    `--restack` or a conflict moves it (in `--no-push` too).
  - Published branches stacked above a mid-stack edit replay and resubmit under
    their leases (`resubmitted <branches> above <branch>`). Unchanged published
    branches whose local head still matches their published head are not
    replayed unless requested (`--restack`, `--tip-only`, `--amend`,
    `--parent`, `--expect-remote`, `--include`, `--landed`).
  - Branches below the tip published by another clone, held by another
    worktree, or under `--parent` stay at their published heads unless amended
    in this tree or named with `--include <branch>`.
  - `--tip-only` reads ancestors at their published heads without locking or
    writing local ancestor refs; `--tip-only --restack` replays only the tip's
    commits onto a rewritten parent's published head.
  - Every worktree holding a moved branch must be clean (refused before
    committing if dirty, unless it has no commits of its own). `gt freeze`
    branches stay put. A tip with no commits above its parent refuses to open a
    PR. Lower branches without a title and body are pushed without opening a PR.
  - A `--no-push` ship uses in-place replay (conflict names `ccx vcs stack rebase`).
  - A conflict stops in a `conflict-<branch>` workspace with rerere off;
    `ccx vcs stack continue` finishes, pushes, submits, and restates PR flags;
    `ccx vcs stack abort` drops the run.

### PR ownership & CI watching

- `--pr-title` and `--pr-body-file` are repeatable and branch-scoped
  (`<branch>=<value>`, bare value applies to tip, `--pr-body-file -` reads
  stdin once before committing). On an open PR, existing non-blank title/body
  are preserved with a warning unless `--replace-pr-text` is passed (blank body
  fills without it). When unscoped `--pr-title` is given without `-m`, it
  becomes the commit subject and an unscoped `--pr-body-file` becomes the
  commit body (`<details>` dropped, `## Heading` folded to `Heading:`).
- `--draft` / `--publish` convert an existing PR in either direction (new stack
  PRs publish by default); `--no-pr` opts out; naming no PR flag makes no
  `gh pr` call. Committing on a branch whose child another worktree holds warns
  and still lands.
- **CI watch:** runs in-process without spawning `gh run watch`. On a branch
  with an open PR, waits via the shared PR cache until the head reaches the
  `ccx vcs pr watch --until ci` verdict (covering both GitHub Actions runs and
  PR status rollup checks like Buildkite), then reads each run once; without an
  open PR, polls runs once a minute.
  - Summary line + `workflow · conclusion · duration · url` /
    `context · state · url` + failing jobs and `--budget`-capped `--log-failed`
    excerpt with `full log:` pointer.
  - `CI failure`: run or check went red (inspect the full log, or delegate to
    `cc-context:ci-triage` on hosts that load reader subagents).
  - `CI unconfirmed`: Buildkite passed as a redundant skip with no full run on
    a PR above holding the head.
  - `CI error`: watch infra failed after a successful push (resume using the
    printed `check:` line — do not re-run ship).
- `--reviews` chains `ccx vcs reviews` after CI settles.

## `ccx vcs reviews`

```
ccx vcs reviews [pr-or-branch...] [--stack] [--interval 30s] [--since 5m|all|<RFC3339>] [--budget N]
```

Streams review verdicts, inline comments, and issue comments for open PRs
(positionals mix PR numbers and branch names; none → current branch's PR;
`--stack` → downstack). Polls every `--interval` (default `30s`), exits when
all watched PRs merge or close, and prints the exact resume command on Ctrl-C.
Delivery is at-least-once. Use `--since 5m` right after a ship to cover the
gap between push and attach. A `changes_requested` review points to
`cc-context:pr-review-triage`.

## Inspecting lanes, stacks, PRs & contribution rules

```
ccx vcs info [--json] [--refresh] [--no-stack] [--no-gt]      # alias: lane
ccx vcs status [--json] [--refresh] [--no-stack] [--no-gt] [--budget N]
ccx vcs guidelines [--json] [--refresh] [--full] [--budget N] # alias: contributing
ccx vcs pr view [<n>...] [-R owner/name] [--body] [--comments] [--budget N]
ccx vcs pr status <n>... [-R owner/name]
ccx vcs pr watch [o/r#]<n> [--repo o/r] [--job <name>] [--until ci]
ccx vcs pr state <n>... --lane-prefix <prefix> [--wait]
ccx vcs pr recreate <n>
ccx vcs job-log <job-id> [--failed-tests] [--budget N]
```

- **`ccx vcs info` (`lane`):** reports vcs kind, selected stack and queue
  providers, repo root, branch, trunk, dirty state, linked-worktree layout and
  which checkout holds trunk, Graphite config/CLI/reachability, GitHub repo
  record, and downstack PRs (on `gt`, a `CLOSED` PR with null `mergedAt` is
  called merged because the Graphite queue squash-merges). Fails soft when
  GitHub or metadata is unreadable.
- **`ccx vcs status`:** one batched query for the whole stack (re-asking
  `mergeable` once on `UNKNOWN`, falling back to REST if GraphQL fails):
  trunk divergence, native/gt parent alignment (flagging a gt parent mismatch
  against the PR base and showing changed-file count), `statusCheckRollup` CI
  and required checks, standing reviews with the commit SHA each was cast on,
  and queue state (Trunk via `ccx.queue=trunk`, where API errors stay `UNKNOWN`
  with no fallback; GitHub; or Graphite merge queue reconstructing the admitted
  snapshot from merge labels, draft queue PRs, activity comments, and
  `gt merge --dry-run` unless `--no-queue-probe`).
- **`ccx vcs guidelines` (`contributing`):** fetches and caches (24h, local
  files re-read every run) PR templates, `CONTRIBUTING.md`, code of conduct,
  and issue config verbatim (`--full` adds issue-template bodies).
- **`ccx vcs pr view [<n>...]` (MCP: `ccx_vcs_pr`):** reads open pull requests
  (up to 30, most recently updated first) or a named set in any state, in
  input order, in one GraphQL query inside `--budget` tokens (default 4000).
  Reports title, state (`draft`, `ready`, `merged`, `closed`), mergeability
  (re-asked once on `UNKNOWN`), rolled-up CI with failing `job <id>` pointers
  for `ccx vcs job-log`, review decision, diff size, head SHA and branches,
  age, and touched files (one per line). `--body` adds descriptions;
  `--comments` merges issue comments, review summaries (with review ids for
  `cc-context:pr-review-triage`), and review-thread comments (`path:line`,
  `resolved`, `outdated`) newest first. Titles and status lines never cut;
  files, body, and comments share the remaining budget fairly across PRs,
  cutting any section over its share with an omission footer and ending with
  one closing line naming the narrower `ccx vcs pr view` call.
- **`ccx vcs pr status <n>...`:** pass all PR numbers in one call (never a
  shell loop or `| head`). Prints one line per PR in input order: repo, queue
  state (`queued`, `queued (failure handling)`, `not queued`, `evicted`,
  `landed`, `unknown`), CI (`ci green`, `ci red: ...`, `ci pending: N running`,
  `ci none`), approvals (`reviewDecision` + logins), and one verdict
  (`landable`, `landed`, `queued`, or `blocked:<causes>` — e.g.
  `blocked:conflict`, `blocked:ci-red,unapproved`, `blocked:mergeable-unknown`,
  `blocked:needs-restack (parent landed)`, `blocked:waiting-on-downstack #N`).
  `Graphite / mergeability_check` never counts as CI. Outside a repo's
  checkout, `o/r#N` or `--repo` reads GitHub alone (no queue lines, never
  `landable`).
- **PR cache & rate-limit handling:** `pr status`, `pr watch`, and `pr state`
  share a 30s per-repo cache across processes. `pr status` waits up to 10m
  through rate limits; `pr state` fails naming the next probe unless `--wait`
  is passed; both fall back to REST + Graphite (`via REST`) when GraphQL fails
  or times out.
- **`ccx vcs pr watch <n> --job <name>`:** exits when that check settles on the
  PR's current head (0 passed, 1 failed or absent, naming the `job-log`
  command).
- **`ccx vcs job-log <job-id>`:** reads one settled job's log even while its
  workflow run is still running, strips terminal escapes, and caps the tail to
  `--budget`; `--failed-tests` prints failing pytest node ids, one per line.
- **`ccx vcs pr recreate <n>`:** replaces a PR orphaned by stale Graphite stack
  metadata.

## GitHub gateway (`ccx vcs gh`), auth & quotas

```
ccx vcs gh [--max-age DUR] -- <gh args>
ccx vcs auth status [--json]
ccx vcs auth token [<owner/name>]
ccx vcs quota [--json]
```

- **App vs. user pool:** read-only `gh` calls (`gh api` GET outside mutations,
  non-mutation GraphQL queries via `-f query=…` / `-F query=@file` / `--input -`,
  `gh search`, or `view`/`list`/`status`/`checks`/`diff`/`watch`) run on the
  read-only GitHub App installation token (`@me` rewrites to the user login;
  non-installation endpoints like `user` or `orgs/ORG/installations` stay on
  the user token). The guard pack rewrites read-only `gh` calls automatically;
  append `# ccx:raw` to stay on the user token.
- **Caching & retries:** `--max-age 5m` serves identical reads from a
  machine-wide cache. Non-watch, non-TTY reads retry transient errors (5xx,
  429, connection reset, TLS timeout) after 2s, 5s, and 15s. Off a TTY,
  `gh api`, `pr diff`, `gist view`, `repo read-file`, and `release download`
  pass `--allow-escape-sequences` and strip escapes (except binary output).
- **Writes & safety:** non-merge writes (`gh pr close`) run on the user token.
  `vcs gh` refuses merges (`gh pr merge`, `pulls/N/merge`, `mergePullRequest`)
  and ruleset/branch-protection writes so merge hooks cannot be bypassed.
- **Quota ledger:** every `vcs gh` and internal ccx request is charged by pool
  (identity × resource: `core`/`graphql`/`search`) to `CCX_CALLER`, else
  `CCI_AGENT_ID`, else the calling script. Any open window under 1,000
  remaining stops reads after confirming `rate_limit`: serves cache if present,
  spills app reads to the user pool while every user window has >50% left, else
  exits 1 with `ccx: GitHub rate limit floor: …` (back off until reset).
  Secondary rate limits hold every ccx request on that token until
  `Retry-After` (or 1m doubled) + up to 30s (`ccx: GitHub secondary rate
  limit: …`). Use `ccx vcs auth status` / `ccx vcs quota --json` to inspect
  pools and spend, and `ccx vcs auth token [o/r]` to mint a `GH_TOKEN`.

## Stack operations, workspaces & cleanup

```
ccx vcs stack restack [--no-stack] [--no-gt]
ccx vcs stack rebase [--no-push]
ccx vcs stack new <name> [--thin | --full-history] [--include <dir>] [--deepen --max-depth <n>]
ccx vcs stack list
ccx vcs stack submit
ccx vcs stack continue
ccx vcs stack abort
ccx vcs stack regenerate --include <dir> | --full
ccx vcs worktree add <name> [--at <commit>]
ccx vcs worktree rm <name> | --path <absolute-path> [--dry-run] [--force] [--wait]
ccx vcs cleanup status [job-id] --json
ccx vcs cleanup wait <job-id> | retry <job-id> | pause | resume
ccx vcs cleanup hold acquire --id <id> --reason <text> | release --id <id> | status
ccx vcs cleanup watchers --json
```

- **`stack restack` / `rebase` / `submit`:** `stack restack` runs
  `stack rebase --no-push` on stack lanes, jj fetch+rebase onto `trunk()`, or
  git replay onto fetched remote trunk. `stack rebase` requires Git 2.56+, uses
  clean indexless/worktreeless replay (linearizing merge commits), and pushes.
  When another lane restacks your parent, run `stack submit` from your branch's
  worktree to replay onto the parent's published head and move any PR off
  `graphite-base/<n>` back onto the parent (never retarget by hand). On plain
  git, `stack submit` replays the checked-out branch onto its PR base (or trunk
  once merged), force-pushes under lease, and retargets the PR.
- **Thin sparse lanes (`stack new`):** defaults to a sparse lane in a ccx-owned
  shallow store (`~/.claude/stores/<key>/<repo>`) for Git (keeping jj behavior
  when unset, and cutting children of non-trunk branches in the calling clone).
  Root files, tracked `.claude`/`.agents`, `ccx.sparseInclude`, and
  `--include <dir>` are checked out without hooks/setup scripts. New stores
  bind via `cc-notes storage bind` (unbound or differently bound stores refuse
  with no fallback to full history). `CCX_STACK_NEW=full` or `--full-history`
  (outside the store) keeps a linked worktree; `--deepen --max-depth <n>`
  deepens when a published parent's base is out of reach. Repos with >5,000
  tracked files also default to sparse lanes when `git config ccx.sparseLanes true`.
- **Conflict workspaces & generated conflicts:** conflicts stop in a sparse
  `conflict-<branch>` workspace with rerere off (root files + conflicted
  directories). Expand with `git sparse-checkout add <dir>`, resolve and stage,
  then run `ccx vcs stack continue` (or `abort`). Generated files merge
  three-way first and stop only on overlapping hunks; resolve other conflicts,
  set up dependencies explicitly, then run `ccx vcs stack regenerate --include <dir>`
  or `--full` (runs `.ccx.toml` generators and stages output without installing
  dependencies). Keep mutable `node_modules`/install state/build outputs
  private to each workspace; download/compiler caches can stay shared.
- **`worktree add --at <commit>`:** cuts a branch at a specific commit of
  fetched remote trunk (e.g. a staging soak) and tracks it there so ship keeps
  it on that commit.
- **`worktree rm` & `cleanup`:** removes authorized unused trees (`--path` also
  deletes orphaned pool worktrees whose admin dir is gone). `--force` discards
  dirty work only — never overrides active sessions, locked trees, or the main
  checkout. Recovery refs preserve committed heads, not uncommitted files. On
  macOS, logical removal returns immediately and a per-user daemon queues
  physical deletion (`--wait` or `cleanup status` / `cleanup wait` to confirm
  completion; a receipt alone does not prove completion); Linux removes
  synchronously. `cleanup pause`/`resume` control the queue (while paused,
  `--wait` fails immediately); `cleanup hold acquire/release` adds an
  operator maintenance hold that `resume` won't lift (never release a hold you
  didn't take). `cleanup watchers --json` inspects watchers read-only; retire
  roots only for authorized unused trees and never disable FSEvents globally.
  Occupied completed conflict workspaces stay in place until inactive.
