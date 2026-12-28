# Changelog

All notable changes to this project are documented here.
The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- `ccx vcs pr view [<n>...] [-R owner/name] [--body] [--comments] [--budget N]`
  and the read-only `ccx_vcs_pr` MCP tool read a repository's open pull
  requests (up to 30, most recently updated first) or a named set in any state
  in one GraphQL query inside a token budget. Each pull request reports its
  title, state, mergeability (re-asked once on `UNKNOWN`), rolled-up CI with
  failing `job <id>` pointers for `ccx vcs job-log`, review decision, diff
  size, head SHA and branches, age, and touched files (one per line); `--body`
  adds descriptions and `--comments` merges issue comments, review summaries
  (with ids for `pr-review-triage`), and review-thread comments newest first,
  sharing remaining budget fairly across pull requests and sections with
  omission footers and one closing line naming the narrower `ccx vcs pr view`
  call when anything is cut. A new capt-hook nudge steers
  `gh pr list|view --json` reads (plain, in `for` loops, or behind
  `ccx vcs gh --` or `ccx format --`) to `ccx vcs pr view`, and `ccx_vcs_pr`
  is auto-approved as read-only. Before, reading pull request details, bodies,
  or comments meant hand-rolled `gh pr list` / `gh pr view` loops.
- `ccx vcs ship -m <msg> --branch <name>` ships from a detached HEAD, the state
  a lane's worktree is in when another worktree holds the pull request's
  branch. It commits at HEAD and pushes HEAD as `<name>` under the same lease
  `ccx vcs push --branch` grades, `--amend` included, so the lane no longer
  falls back to a raw `git push --force-with-lease`. The local `<name>` and the
  worktree holding it stay untouched, and ship names that worktree as stale. It
  refuses `--branch` naming trunk or no local branch, and the flags that place,
  restack, or describe a pull request, before anything changes. Before, ship
  refused every detached HEAD.
- A machine with no GitHub App key reads on the app's quota through a token
  another machine minted. `ccx vcs auth token --json o/r` prints the app's
  read-only installation token for the repository's account, with its app,
  installation, expiry, and permissions, on one line, minted again when it has
  under 55 minutes left. When `CCX_GITHUB_APP_TOKEN_FILE` names a file holding
  that line, ccx reads every repository of that account through its token and
  mints none, and `GH_TOKEN` or `GITHUB_TOKEN` no longer pins reads to the
  user's token, since a launcher that sets both, such as cc-remote's worker
  terminal, sets `GH_TOKEN` for writes. A missing file, another account, or a
  token near expiry keeps the read on the user's token. Before, a cc-remote
  worker read everything on the user's token, uncached and unfloored, since
  its `GH_TOKEN` pinned it and no app key was there to mint with.
- `ccx vcs worktree add <name> --at <commit>` cuts `<name>` at that commit of
  the freshly fetched remote trunk instead of its head, and tracks it on trunk
  there, so a branch can start on the commit a deploy serves. It refuses a
  commit the remote trunk lacks, a `<name>` that exists locally or on the
  remote, a repository with no remote, and a jj workspace.

### Fixed

- Grok CLI now loads the plugin's `SessionStart` hook without a load error.
  The plugin ships `.grok-plugin/plugin.json`, which Grok reads before
  `.claude-plugin/plugin.json`, and points it at `hooks/grok-hooks.json`, a
  copy of the Claude hook without the `async` field Grok rejects. Claude Code
  still reads `hooks/hooks.json` and runs the hook async.
- `ccx vcs gh` refuses a merge by naming `ccx vcs merge <pr>
  --match-head-commit <sha>`, which the merge hooks gate, and a refused
  `gh pr merge` also names a gh shim that sets `CCX_GH_RUN_GUARDED=1`. A
  ruleset or branch protection write names plain gh. Before, every refusal
  said "merge with gh pr merge", so a refused `gh pr merge` on a host whose gh
  shim sends it through ccx unguarded pointed at itself and left no way
  forward.
- A `ccx vcs gh` read takes the app's token until 5 minutes before it expires,
  and only a watch, which keeps its token for as long as it runs, still needs
  50 minutes left. A read that fails past its token's expiry runs again on a
  fresh one without passing the failed attempt's output on. Before, every read
  needed 50 minutes, so a token a launcher
  pushed once through `CCX_GITHUB_APP_TOKEN_FILE`, which has 55 to 60 minutes
  left, served reads for its first 5 to 10 minutes, and every read after that
  ran on the user's token, whose 5,000-request core quota every worker of
  that launcher shares, so parallel workers listing Actions runs and jobs hit
  ccx's floor and stalled until its reset while the app's 15,000 sat unused.
- `ccx code search` and `ccx code match-answers` no longer count a
  plain-language query's stop words, such as "of", "after" and "a", as word
  matches, so a chunk that matches by meaning alone can outrank one that only
  shares "of". A symbol query such as `listOf` keeps every token. Before, for "durability of writes after a crash", every
  chunk containing "of", "after" or "a" scored about 0.016, and the one chunk
  that matched by meaning, with the best cosine of 0.32, scored 0.0082 and
  ranked 6th of 7.
- The `enumerator` agent returns within a budget of 30 tool calls. It gathers
  each lane for every name in one call and reads about ten candidate sites per
  call, and at the budget it returns the proven set plus the candidates it
  didn't reach, under **Unverified**. It answers membership only, listing any
  per-member analysis a brief asks for under **Not covered**. Before, its prompt
  ranked exhaustiveness above everything and named no exit, so it read one site
  per model turn. In one session, the runs that made 60 to 200 tool calls took
  10 to 27 minutes while the caller's lane sat blocked, though no single tool
  call took longer than six seconds.
- `ccx vcs push --branch <name>` and `ccx vcs ship --branch <name>` from a
  detached HEAD refuse to force over commits the worktree holding `<name>`
  pushed. A rewrite from a detached HEAD is now graded by HEAD's own reflog
  only; before, `<name>`'s reflog, which records the holding worktree's
  commits, made that worktree's pushed work read as this one's history, and
  the push dropped it.
- `gh run watch <id>` and `gh run view <id>` through `ccx vcs gh` no longer
  spend the REST core pool. A watch made four core requests a poll (the run,
  its jobs, its workflow, and annotations), about 700 an hour across this
  Mac's lanes; ccx now runs it itself as one GraphQL query a poll, admitted,
  charged as it is sent, and cached for 30 seconds like any read of one run, so
  a watch `timeout` kills is still charged and two lanes watching one run share
  a query. It prints a line each time the run or a job changes status and
  exits once the run completes, 1 under `--exit-status` unless it succeeded.
  `gh run view <id>` with no flag but `--repo` is one GraphQL query too,
  printed as a title line, its trigger, and a line per job. A
  `gh run view <id> --json` read rewritten to GraphQL is now cached for at
  most 30 seconds, as its REST form was.
- `ccx vcs ship` pushes the branch it ships and never restacks or pushes a
  parent another clone published. When the parent has a published head and
  this working copy never checked it out, ship keeps it and every branch below
  it there, as `--parent` does, unless this working copy holds unpublished work
  on one, and the dry run plans the same: no restack line and no pull request
  head for them. A branch with no commit of its own above its parent refuses in
  the dry run as in the ship, saying GitHub opens no pull request without one.
  Before, a builder's ship of a branch cut at another builder's pushed branch
  planned that branch's restack once trunk moved and force-pushed and
  resubmitted it with the tip; with no commit of its own the branch refused
  for want of a pull request title, a refusal the dry run showed only as a note.
- `ccx vcs ship`, `ccx vcs stack new --parent` and `ccx vcs stack submit` read
  a tracked base whose local head trails its published one, behind it or
  rebased since by another clone, at that published head when the branch sits
  on it. The chain they adopt starts there, so untracked branches at trunk
  commits below it are never counted as stack members, and ship records the
  branch on it without replaying its commits. In the github-stack lane ship
  also stacks a branch on the nearest pushed branch below it that has no pull
  request, and `--parent` takes such a branch, tracking it onto its own
  nearest tracked ancestor. Before, `stack new` refused a branch on a rebased
  base as sitting on untracked branches that form no single chain, and ship
  skipped the branch with no pull request, picked the base's stale local head,
  and refused because the branch's commits did not replay onto it.
- GitHub's secondary rate limit no longer fails a `ccx vcs gh` read, write, or
  merge, or moves an app read onto the user's token. A 403 or 429 that names
  it, on the app's token or the user's, writes a hold for that token into the
  machine's quota ledger: until the refusal's Retry-After, else its spent
  pool's reset, else a minute doubled on each refusal that follows. Every
  request on that token from any ccx, `ccx vcs merge` included, waits until the
  hold lifts plus up to 30 seconds, prints one `ccx: GitHub secondary rate
  limit:` line, and runs, the refused request again included. Before, a
  gateway read retried the 429 within 22 seconds, an app read spilled onto the
  user's token and was refused there too, and every caller got the refusal
  back.
- `ccx vcs ship` keeps a branch on trunk at the commit it sits on. Its own work
  stays on that trunk commit with or without commits of its own and with or
  without `--no-push`, and the stack rebase keeps a never-published trunk
  branch on its base while it merges cleanly, as it already kept a published
  one. Only `--restack` or a conflict with the fetched trunk moves it. Before,
  a `--no-push` ship, a ship of a branch with no commit of its own, and the
  first push of a new branch each replayed it onto trunk's head, so a branch
  cut at the commit staging serves left that commit on its first ship.
- `ccx vcs ship` no longer force-pushes a rewrite no flag asked for. In the
  gt and github-stack lanes a published branch, the tip included, that the
  run would replay onto a new base while its local head still holds its
  published head is refused before the push, naming each branch's published
  head and the head it would push; `--restack` replays them, and `--tip-only`
  ships the tip alone when it stays put. `--amend`, `--parent` and
  `--expect-remote` ask for the tip's rewrite and the branches above it,
  `--include` for the branch it names, and `--landed` for the branches stacked
  on the branch it names. On the git lane a HEAD that rewrote its own
  `origin/<branch>` is refused, naming `ccx vcs push`, and on jj a bookmark
  whose remote head `@-` dropped, naming `jj git push --bookmark`. Before,
  shipping one commit on a native-stack branch whose parent had landed
  replayed the branch onto trunk and force-pushed it, and a git-lane branch
  amended after its push was force-pushed under a lease, both rewriting
  commits a reviewer had already seen. `--tip-only`, `--restack`, `--landed`,
  `--new-pr`, `--all-lanes` and `--include` are refused outside the gt and
  github-stack lanes instead of being ignored, and a github-stack ship's
  report opens on `lane github-stack`.
- A fresh machine's first `ccx vcs ship` in cc-context commits instead of
  being killed mid-hooks. `scripts/build-chunk-grammars.sh` builds its 23
  tree-sitter grammars at once, one single-threaded zig link per core, in 227
  seconds instead of 442 on an 8-core Sprite, and a cold ship finishes in 445.
  Before, it linked them one at a time, the cold hook run needed 646 seconds,
  and the 10-minute `render.runTimeout` guard on ship's prek run killed it
  with nothing committed. The modules are unchanged byte for byte.

- Every ccx verb's `--dry-run` leaves `.git/gh-stack`,
  `ccx-stack-receipts.json` and `.graphite_metadata.db` as it found them and
  takes neither stack lock. `ccx vcs stack move --onto main --dry-run` on an
  untracked branch tracked it onto main, and `ship`, `stack rebase` and
  `stack drop` with `--dry-run` reparented a branch whose landed parent's ref
  was gone, since each healed the catalog before the step that knew it was a
  dry run. A dry run now keeps those writes in memory, where the rest of the
  run reads them back, so it prints the plan it printed before.
- `ccx vcs ship` adopts an untracked branch onto a tracked branch it was cut
  from, never onto a sibling cut from the same commit. The nearest tracked
  ancestor matched a branch's reflog, whose first entry is the commit the
  branch was created from, its parent's commit. So a sibling grown past that
  commit still matched it, the tie went to the name that sorts later, and an
  untracked `spike-wire` cut from `spike` was adopted onto `spike-scan`. The
  match now skips a branch's `branch: Created from` and `branch: Reset to`
  entries, and still reads the heads a rewritten parent held (#343).
- A pushing `ccx vcs ship` keeps each branch below the shipped one that another
  lane's worktree holds, or another lane's cci claim names, at its published
  head, with every branch below it, as `ccx vcs stack rebase` does since #380.
  The ship leaves it out of its restack and its push, the dry run plans the
  same, and both name it with the `--include <branch>` that takes it into the
  run. Before, a ship from a branch cut on a parent another worktree held
  restacked that parent onto trunk and pushed it, so a builder shipped with a
  raw `git push`.

- `ccx code grep` and the `ccx_code_grep` MCP tool answer "no matches" when
  literal text with no hits, such as `f"cci:{`, fails as the regular
  expression its automatic retry runs. The retry asks only Go's `regexp`
  whether the text is a regular expression, while ripgrep and grep each read
  their own dialect: ripgrep refused `f"cci:{` with `regex parse error:
  repetition quantifier expects a valid decimal` (exit 2), GNU grep warned
  `? at start of expression` on `(?i)zz` (exit 1), and the search returned
  that error. Now any exit status the engine itself returns on the retry
  keeps the literal pass's answer; an explicit `--regex` still returns the
  engine's error.

- `ccx vcs gh` retries every read that is neither a watch nor on a terminal
  when it fails on a transient network error, and a TLS handshake timeout now
  counts as one. Before, only a cached read or a `gh api graphql` query was
  retried, so a `gh pr view`, `gh pr checks`, or `gh api` REST read run with
  `--max-age 0s`, as the long-running drive's lander and the monorepo's
  `stack-enqueue` run them, failed on the first
  `net/http: TLS handshake timeout` and ended the landing that made it.

- `ccx vcs ship --dry-run` on a shallow clone previews a stack whose bases this
  checkout lacks. It fetches each missing base's published head into origin's
  remote-tracking refs and deepens the clone to each merge base, as the run
  does, and plans from those refs without cutting a local branch. Before, it
  fetched nothing, so it refused every base it found no local branch for and
  failed `found no common commit in this shallow clone` on a depth-1 clone,
  such as a cc-remote Sprite's, which the run itself ships from.
- `ccx vcs ship` on a depth-1 branch deepens the clone to the merge base of the
  branch and the head it moves onto before it reads the branch's own commits.
  Before, `git replay` was handed the parent of the shallow boundary, which the
  clone lacks, and the ship and its dry run failed with `fatal: ambiguous
  argument`.
- **`ccx vcs ship` and `ccx vcs stack submit` carry the branches stacked
  above them, wherever they are checked out.** Ship left a published branch
  above the one it shipped where it was whenever another working copy had it
  checked out, so that branch's pull request kept the parent's old commit.
  Once the parent landed, a server-side rebase replayed the old commit over a
  fix pushed above it. Ship now moves and resubmits every published branch
  above the shipped one, moving each clean working copy that holds one onto
  its new head. It refuses before the commit forms when one holds uncommitted
  work, except over an empty branch, which stays put. `--tip-only` still
  leaves them all where they are, and `--all-lanes` no longer changes what
  ship carries. `stack submit` likewise submits a published branch stacked on
  the branch checked out here that another lane's working copy holds or
  another session claims, where it skipped it or kept it at its published
  head.
- `ccx vcs gh`, and each gh child of a ccx command, charges the ledger each
  request gh sent, once it exits, to the pool its URL draws from, read from
  the request lines `GH_DEBUG=1` has gh print, which never reach stderr.
  Before, ccx charged one request before gh ran, so `gh api --paginate`
  charged one for all its pages, and a command that sent none, such as
  `gh api 'repos/{owner}/{repo}'` outside a checkout, charged one. An app
  read with `--repo` no longer looks up the checkout's repository, a GitHub
  read when its cache is cold.

- `ccx vcs gh` off a terminal runs `gh api`, `gh pr diff`, `gh gist view`,
  `gh repo read-file`, and `gh release download` with
  `--allow-escape-sequences` and strips every terminal escape sequence from
  what they print, so a job log, file, diff, gist, or asset saved to a file or
  piped on keeps its text and no escape code. Output whose first 512 bytes
  `http.DetectContentType`, the sniff gh's own guard uses, calls binary once
  their escape sequences are gone passes through verbatim, so a release
  asset is never corrupted, while the BEL closing an OSC hyperlink no longer
  makes a log look binary. Before, gh since v2.97.0 refused such text
  carrying an escape byte whatever its stdout was, so
  `gh api repos/o/r/actions/jobs/N/logs > log.txt`, which the gh hook rewrites
  into `ccx vcs gh`, saved nothing and printed `the response contains terminal
  escape sequences; pass --allow-escape-sequences to output it anyway`.
  `ccx vcs guidelines` reads a raw `CONTRIBUTING.md` the same way, and
  `ccx vcs job-log` leaves both steps to the gateway.
- `ccx vcs ship` runs its prek hooks with the repository's mise config
  trusted, through `MISE_TRUSTED_CONFIG_PATHS` set to the repository root for
  the hook child alone, so a hook whose entry is `mise exec` runs in a fresh
  clone. Its summary names each hook that never ran apart from the ones that
  failed, as `hooks failed: biome · hooks not run: golangci-lint`: a hook
  prek could not start, one whose command was missing (exit 126 or 127), one
  mise refused to start, and a golangci-lint that reported only typecheck
  issues, since its packages never loaded. Before, mise refused every
  untrusted clone's config with exit code 1, which ship read as
  golangci-lint's "issues found", so it committed and pushed a change no
  linter saw and its summary read `hooks failed: ensure-wasm,
  golangci-lint-fmt, golangci-lint`.
- The `golangci-lint` commit hook and `task lint` run under the Go that
  `mise.toml` pins, through `mise exec go golangci-lint --`. Before, they ran
  under the Go on `PATH`, and on a machine whose Go is newer than the one
  golangci-lint was built with, such as a Sprite's Go 1.27.3 under
  golangci-lint 2.13.2, every package failed its typecheck with "export data
  version 5 is greater than maximum supported version 4".
- `ccx vcs ship --parent <p>` on the gt lane publishes a branch below the tip
  that this working copy checked out and amended, and another lane's working
  copy does not hold now, with the run. Before, it kept every branch below the
  tip at its published head and refused one carrying an unpublished amend as
  another lane's, telling you to pass `--include`, a flag only `ccx vcs stack
  rebase` and `ccx vcs stack submit` had. `ccx vcs ship` now takes
  `--include <branch>` too, so that refusal names a flag the command has.
- An MCP tool call whose `repo` is an https git URL runs in a shallow clone
  ccx keeps at `clones/<host>/<path>` under its cache. The first call clones
  the remote's HEAD and each later call fetches it again. Before, the URL was
  joined to the declared root as a path, so `ccx_code_search` in literal or
  structural mode ran `rg` or `ast-grep` in a directory that did not exist.
  Semantic search of the clone answers only from an index it already has,
  since a server builds only the index of the checkout it started in.
- ccx's own GitHub reads go through its rate-limit ledger. The native stack
  reads `ccx vcs ship`, `ccx vcs status` and the Graphite provider make are
  admitted through the floor and charged. When GitHub answers one on the app's
  token with a rate limit, or the installation's pool is under the floor, the
  read runs again on the user's pool, and the pull request lookup then reads
  REST. Every `gh` child ccx runs is admitted and charged too, and a
  rate-limited one moves to the user's pool. A `GH_TOKEN` ccx minted for an
  installation is charged to that installation's pool. Before, these reads
  bypassed the ledger, so a spent installation pool failed `ccx vcs ship`
  outright.
- ccx passes over a mise shim on `PATH` while another executable of that name
  is reachable, for rg, gt, gh, jj, uv, git and every other tool it spawns, and
  falls back to the shim when it is the only one. Before, ccx ran the first
  match on `PATH`, which on a Mac with mise's shims directory ahead of
  `/opt/homebrew/bin` is the shim, so `ccx code grep` in a checkout whose
  `mise.toml` is untrusted exited 1 with mise's "Config files in ... are not
  trusted" instead of searching.
- `ccx vcs gh` refuses a read once any open rate-limit window of its pool is
  under the floor, and moves an app read onto the user's pool only while every
  window of that pool has over half its limit left. Before, one window with
  room admitted the read, but GitHub refuses a request counted in a spent
  window: on Nov 11 the app's GraphQL header window sat at 0 while
  `rate_limit` reported 5791 left, so app reads spilled onto the user token,
  spent its header window to 0 as well, and every `stack-enqueue` failed with
  "API rate limit already exceeded" for 20 minutes. A fresh `rate_limit` read
  now replaces the balance header-less charges wore down, so a false low
  estimate no longer refuses either.
- `ccx vcs ship` unstages what it staged when a commit check such as
  `public-names` refuses the ship, or anything else fails before its commit
  lands: the whole index after a sweep, the named paths after a path-scoped
  ship. Before, a refused ship left its own sweep staged, and the next ship,
  run after fixing the refused file, read that sweep as your staging: it
  committed the refused copy and left the fix uncommitted.
- `ccx vcs ship` with a staged index refuses while a tracked file has changes
  the index does not stage, a partially staged file included, and names each
  file. Before, it committed the staged half of such a file and named the rest
  as left uncommitted, so an edit made after `git add` went out stale.
- `ccx vcs ship --dry-run` plans the adoption `ccx vcs ship` makes of a parent
  Graphite and the native stack do not track, given by `--parent` or found as
  the open pull request a new branch was cut from: it tracks that parent, and
  each untracked branch below it, onto its open pull request's base first.
  Before, the dry run refused "gt state has no parent for <parent>" while the
  ship itself went through. Both lanes now say "tracked <parent> onto <base>,
  the base of its open #N".
- `ccx vcs ship --dry-run` on a branch cut from another untracked branch, with
  no `--parent`, plans the untracked branches ship tracks bottom-up below it,
  and a dry run that refuses an unfetched `--parent` stops there. Before, both
  failed with "gt state has no parent for <parent>".
- `ccx vcs ship --no-push` and its `--dry-run` read a branch that holds its
  parent's head as on its parent, whatever base its stack records. Before, a
  branch rebased by hand onto its parent's new head drew "kept <branch> on its
  published base though <parent> moved — run ccx vcs stack rebase", or "is
  published to the remote, so the restack would leave it off its parent", and
  the rebase it named did nothing.
- `ccx vcs stack submit --parent <upper>=<new> --pr-title <new>=<title>
  --pr-body-file <new>=<body.md>` opens `<new>`'s pull request with that title
  and body. Before, the title and body were refused as naming a branch outside
  the stack, since the check ran before `--parent` took `<new>` into the run.
- `ccx vcs stack submit --parent <upper>=<new>` puts a new branch between two
  pull requests of one native GitHub stack in a single submit. The upper pull
  request keeps its number: it leaves the stack, takes `<new>` as its base, and
  the stack is linked again as lower, new, upper. Before, the upper pull request
  was retargeted but left out of every stack, and later submits called it
  unchanged and never linked it; a native pull request now counts as unchanged
  only while it sits right above its parent's. The fork refusal names the insert
  command beside its other two remedies.
- The cleanup daemon no longer deletes a worktree that something took up again
  after its removal was requested. A job follows a moved `HEAD` only when the
  move came within an hour of the request; a later move blocks the job
  `identity`, because a lane polling from the tree between commands leaves no
  process for the activity scan to see.

### Added

- `ccx vcs job-log <job-id> --failed-tests` prints, one per line, the pytest node
  ids in the short test summary of the pytest run that failed the job's step, and
  nothing when no such run ended it. A summary the job printed before other
  output failed it, such as a negative control's expected failure, names no test.
  `lr own-red` reads a red job through it.
- `ccx vcs merge --red-on-main <run>` compares a red job's failing tests with the
  run's failed jobs, read the same way, in any job: the PR's red is inherited when
  the run fails every test it fails. Pytest shards rebalance as the test set
  changes, so yasyf/cc-skills#3658 was refused for `pytest 1/12` while the one
  test it failed was red on main in `pytest 12/12`. A refusal names the tests the
  run does not fail. A red job whose log names no test still compares by job name,
  and a job log it cannot read refuses the merge with the read error.
- The guard pack rewrites a raw `git rebase <args>` in a shallow clone to
  `ccx vcs rebase -- <args>`, with the same arguments and exit code, so the
  rebase first deepens to the merge base. A lane on a Sprite's depth-1 checkout
  that typed `git rebase origin/dev` replayed an older branch from the initial
  commit. The rewrite reaches a `git rebase` in a `&&` chain or after a `cd`.
  It leaves alone `git -C <dir> rebase`, an env-prefixed rebase, a command
  ending in `# ccx:raw`, and every rebase outside a shallow clone.
- `ccx code read`, `ccx code outline`, `ccx code deps` and `ccx vcs history` take
  several paths, as `ccx vcs diff` and `ccx code grep` already do. Each path runs
  under an even share of the one `--budget`, so a large file cannot spend the
  budget the others need, and the reports print in argument order; `vcs history`
  heads each file's commits with `# history <path>`. `--section` on `read` and
  `outline` names lines of one file and is refused with more than one path.
  `code search` and `code related` keep one `[path]`, since their semantic engine
  reads it as the repository to search. A lane that passed two files to
  `ccx code read --full` got "accepts 1 arg(s), received 2".
- `ccx vcs diff` takes any number of paths after its optional source:
  `ccx vcs diff a.go b.go`, or `ccx vcs diff main a.go b.go`. They restrict the
  diff as `--glob` does, under one `--budget`. The first argument is the source
  unless it names a file or directory; after `--` every argument is a path, which
  names a deleted file. A lane that passed two files got "accepts at most 1
  arg(s)" and fell back to the whole diff.
- `ccx vcs stack move --onto <parent>` moves the checked-out branch and the branches above it onto
  a new parent on a native GitHub stack lane, keeping every pull request. A pull request a native
  stack holds on its old base used to stay there, or `stack submit --move` opened a new pull
  request and closed the old one; the verb unstacks, retargets the pull request in place, links
  it into the parent's stack, and links the pull requests left below it again. A lane that had to
  put a fix below an open pull request shipped the fix standalone with a recorded land order.
- `ccx vcs diff --stat` prints each changed file's added and removed line counts, like
  `git diff --stat`, with a totals header. It reads each file's hunks and classifies no symbols, so
  it is cheap on a large diff, and it prints no file content, so it masks nothing. A lane that
  reached for `--stat` got `unknown flag` and fell back to plain git. It cannot combine with
  `--full`.
- `ccx vcs pr watch --until ci` exits 0 once every check on each pull request's current head has
  finished and passed, and 1 once one finished failing, naming it, or when the pull request closed
  first. It reads the head from a poll made after the watch began, as `--job` does, and gives a
  fresh head its first minute for its workflows to register before it calls it green. A wait on one
  `--job` passes while the head's other jobs still run; this waits on all of them.
- `ccx vcs ship --pr-title-file` and `ccx vcs stack submit --pr-title-file` read the pull request
  title from a one-line file, scoped by branch like `--pr-body-file`, with `-` reading stdin.
  Claude Code's worktree-isolation sandbox refuses an argument that pairs a quote with the word
  git, so a title such as "find the merge base over git instead of GitHub's compare API" could not
  ship from an isolated agent. Naming the same branch's title through both `--pr-title` and
  `--pr-title-file` is refused, as are blank and multi-line title files.

### Fixed

- **`ccx vcs ship --dry-run` on a mid-stack branch plans the restack the ship
  makes.** The report read each branch's base from this checkout's stack record,
  which a restack run in another checkout leaves naming a base the branch no
  longer holds. From #41015, mid-stack in native stack #53276 of
  Forge-AI/monorepo, `--tip-only` planned a restack of that one branch that
  rewrote 17,779 paths, and a plain ship planned to move the green, approved pull
  requests below it onto trunk. The ship itself reads the furthest of the
  parent's head and the recorded base that the branch still holds, and keeps an
  ancestor whose open pull request merges as it stands at its published head.
  The report now reads both the same way, so on that stack it plans the shipped
  branch alone. Each restack line names the commits its replay carries, as
  `replays <base>..<head>`.

- **`ccx vcs worktree add` refuses to add a worktree to a Claude Code plugin
  clone.** A clone under Claude Code's `plugins/marketplaces` or
  `plugins/cache` is replaced when Claude Code updates the plugin, and that
  deletes its `.git/worktrees`. A lane added from
  `~/.claude/plugins/marketplaces/skills` lost its worktree's registration at
  5:11 PM on Nov 6, partway through a ship. The refusal names a clone of the
  same remote whose worktrees sit in a worktree pool, or says to clone the
  remote outside the plugins directory when there is none. `ccx vcs stack new`
  and a stack rebase's conflict workspace refuse the same way, since they add
  their worktrees through the same step.
- **`ccx vcs ship` and the stack verbs no longer give a branch the pull request
  of an earlier branch with the same name.** They find a branch's pull request
  by its head branch name and, with no open one, took the newest closed or
  merged one. In Forge-AI/monorepo, `release-simplify-2` picked up #30312,
  merged months earlier from a branch of that name, and `ccx vcs ship` failed
  in its stack rebase on that pull request's head, which the checkout did not
  hold. A closed or merged pull request now belongs to the branch only when the
  branch's tip holds its head, sits inside it, or carries its commits as a
  rebase or merge-queue restack leaves them. Otherwise the branch has no pull
  request, and ship opens a new one.
- `ccx vcs stack move --onto <parent>` and `ccx vcs stack submit --parent
  <branch>=<parent>` take a `<parent>` from outside the checked-out branch's
  stack into the run. It stays at its published head, the branch is rebased onto
  it, and gt records the new parent when the run finishes; `--dry-run` prints the
  move as `onto <parent> (was <old parent>)`. A lane moving a branch published
  onto trunk with `ccx vcs stack move --onto yasyf/upload-cleanup-class` got "was
  published onto dev and gt records it on dev, and neither is in this run" and
  was told to run `gt track` by hand. Without a named parent, that refusal is
  unchanged.
- **`ccx vcs pr status` stops counting a failed Buildkite build behind another
  status as a running check.** Forge-AI/monorepo#51823 read `ci pending: 1
  running` for two hours at head 1a74d25 with every check finished. Its
  `emergency-head` status passed while linking build 117631, which failed, and
  the redundant-skip proof read every passing status with a Buildkite link as
  that build's own verdict, so a build that never passed counted as one still
  running. The proof now reads only the status a build reports for its own
  pipeline, `buildkite/<pipeline>`. `ccx vcs ship` uses the same proof.
- **`ccx vcs ship` reads its CI verdict off the pull request's checks, Buildkite
  included.** Ship printed `CI success` for Forge-AI/monorepo#52013 once its one
  GitHub Actions workflow passed, while `buildkite/test` on the same head was
  red, because the verdict counted only Actions runs. Ship waits for the verdict
  `ccx vcs pr watch --until ci` gives the head. A pending Buildkite status keeps
  it waiting, and a red one is `CI failure` with the build's URL in the report.
  A Buildkite build that passed as a redundant skip, with no full run above it,
  is `CI unconfirmed`. A shared pull request cache that cannot be read is
  `CI error`, not a verdict from the Actions runs alone.
- **`ccx vcs push` and `ccx vcs ship` refuse a push that would close an open
  pull request.** A lane resolving a rebase conflict pushed while HEAD still sat
  on the base, and GitHub closed Forge-AI/monorepo#50894 and #50896, since a pull
  request whose head carries no commits over its base is closed on the push.
  Push now refuses while a git rebase, merge, cherry-pick or revert is stopped in
  the working copy, as ship already did for a rebase, naming the command that
  finishes or drops it. Ship refuses a merge, cherry-pick or revert under
  `--no-commit`, since its own commit would otherwise conclude one, and now
  refuses a ccx stack rebase stopped on a conflict in its own working copy too,
  pointing at `ccx vcs stack continue`. A force push whose head the remote trunk,
  or the gt parent's remote head, already holds is refused while the branch's
  open pull request is based there, naming the pull request and the base; GitHub
  is asked for the pull request only when one of them holds the head. In the
  graphite lane, a branch sitting at its parent's head with an open pull request
  is refused before the submit pushes anything.

- **`ccx vcs ship` no longer spawns `gh run watch`.** Its CI wait ran one
  `gh run watch <run> --interval 60` child per workflow run, outside the shared pull
  request cache, and a lane that wanted to stop the wait could not end a child its
  process guard had no record of starting. A branch with an open pull request now
  waits through the shared cache until every GitHub Actions suite on the pushed head
  finishes, the head moves on, or the pull request closes, then reads each run once
  for the report; a branch without one reads each run once a minute until it
  concludes. The wait runs in ship's own process, so stopping ship stops it. The
  live `gh run watch` stream on a terminal is gone; ship prints one line naming the
  pull request it waits on.
- **`ccx vcs stack list` works in a checkout with no stack metadata.** A clone
  with neither a native `gh-stack` catalog nor a Graphite
  `.graphite_repo_config`, as on a fresh Sprite, failed with `gtmeta: read
  ".../.graphite_repo_config": no such file`. A stack read now treats Graphite as
  present only when its config is, and otherwise reads the native catalog, which
  takes its trunk from `origin/HEAD` while empty; the branch lists as untracked
  on that trunk. Nothing is written to the checkout's metadata.
- **A rebase in a shallow clone deepens to the merge base instead of replaying
  from the boundary.** `ccx vcs rebase`, `ccx vcs stack rebase`, `submit`,
  `restack` and `ship` check whether the branch's history meets its target.
  When the shallow boundary cuts it first, they fetch 256 commits below each
  boundary the two reach, doubling the step until they meet, at most 16384
  commits and never `--unshallow`. Only then does the rebase run, so it replays
  only the branch's own commits. A branch still cut after the cap is refused
  before anything moves. A Sprite's depth-1 monorepo checkout found no merge
  base for an older branch, and a raw rebase replayed it from the initial
  commit; ccx's own verbs refused and asked for a manual `git fetch --deepen`.
  The deepen fetches the boundary commits themselves, so a local branch with
  unpushed commits deepens too, and a fetch that meets another worktree's
  `shallow.lock` retries.
- **`ccx vcs ship -m` on a clean working copy says it left `-m` unused.** With
  nothing to commit over commits trunk lacks, ship goes on as `--no-commit` and
  never applies the message; the report now adds `-m left unused: --amend -m
  rewords the tip`. `--amend -m` rewords a published tip on a clean working copy
  and pushes it in the git, jj, Graphite and GitHub stack lanes, now covered by
  one test per lane. A lane that needed only a trailer on its pushed tip read the
  `--no-commit` line as ship having no reword and amended with git by hand.
- **`ccx vcs merge` merges a pull request outside any stack through GraphQL.** It
  calls `mergePullRequest` with `expectedHeadOid` set to the pinned head, and the
  mutation's answer carries the merge commit. The `--admin` account check reads
  `viewer` through GraphQL too, so a plain merge makes no REST call.
  A lane hit two REST secondary rate limits on `PUT /pulls/{n}/merge` while its
  GraphQL quota still had room, and merged through GraphQL by hand. A stack
  member still goes through `merge-async`, which only REST serves and GraphQL's
  `mergePullRequest` refuses; a secondary limit there now waits out its
  `Retry-After`, a minute at least, prints the wait, and retries once, where
  the client used to wait twice for one and two minutes.
- `ccx vcs ship` and `ccx vcs stack rebase` take the local head over a remote that holds only a
  copy of the branch's last push, as GitHub leaves one after `gh stack merge` squash-lands the
  parent and replays the child onto trunk. A lane that had amended the child since its last push
  was refused with `has diverged from origin/<branch> — someone pushed to it`, though nobody had.
- `ccx vcs ship` and `ccx vcs stack rebase` on a native GitHub stack lane cut a pull request's
  base from origin when this checkout has no local branch of it, then record the stack on it. They
  used to refuse with a `git fetch origin <base>:<base>` to run by hand, which lanes on a fresh
  worktree hit on every stacked pull request. `ship --dry-run` still fetches nothing, so it names
  the base the ship would cut and the fetch that previews past it.
- In a shallow clone, `ccx vcs ship`, `stack new`, `stack rebase`, `stack submit` and
  `worktree add` deepen the clone from origin, up to 4096 commits, when a branch they record has
  no merge base with its parent yet. A branch cut from origin in a shallow checkout used to fail
  with `git merge-base <a> <b>: git: exit status 1:`, since git prints nothing on that exit. A
  merge base still missing after the deepen, or one a `--dry-run` would have to fetch, now names
  the shallow clone and the fetch that fills it; two unrelated histories say they share none.
- `ccx vcs stack rebase --no-push` leaves a branch above the one checked out here alone when
  another lane's working copy holds it, as the pushing run does. The no-push run skipped that check
  and rebased the branch, resetting the other lane's live worktree. `--dry-run --no-push` now prints
  the same held lines the real run acts on. `ccx vcs stack continue` applies the saved plan, so it
  inherits the held set.
- `ccx vcs ship --dry-run` no longer refuses for want of `-m`, `--amend`, `--no-commit` or
  `--pr-title`. A dry run writes no commit, so it has no message to need; the refusal made a lane
  invent a title only to preview where a ship would go.
- `ccx vcs pr watch --job` and `--until ci`, `ccx vcs pr status` and `pr state`, `ccx vcs status`,
  and `ccx vcs info` no longer grade a freshly pushed head with the previous commit's checks. They
  read a pull request's checks off its last commit, and for a few seconds after a push GitHub
  already names the new head while that last commit is still the old one: on yasyf/cc-context#836,
  three seconds after a push, `gh pr checks` listed the old commit's 35 passing checks and exited
  0 while the new head had no check run and no workflow run at all. A watch could then report the
  job passed on the new head. Each reader now asks for that commit's oid and takes its checks
  only when it is the head, so the head reads as having no checks yet until GitHub catches up.
- `ccx vcs pr watch` stopped by a timeout or signal before its end now says so: one stderr line,
  `pr watch: stopped with no verdict for <repo>#<n> on <head sha9>, …`, where it printed only
  `ccx: context canceled`. A watch on a pending head prints nothing until something changes, so a
  background watch killed mid-wait read as one that exited with nothing to report.
- `ccx vcs gh --max-age` no longer serves a cached answer about check, commit status, or workflow
  run state: `gh pr checks`, `gh pr status`, `gh run`, `gh workflow view`, a commit's check-runs,
  check-suites, or statuses, actions runs or jobs, and any field, `--jq`, or GraphQL query naming
  `statusCheckRollup`, `checkRuns`, `checkSuites`, or a status field. Only a read that exited 0 was
  stored, and `gh pr checks` exits 0 only when every check passed, so the cache held exactly the
  green answer and served it for up to `--max-age` after a push from anywhere but this machine's
  ccx moved the head. A lane that polled with `--max-age 5m`, as the long-running watcher rules
  ask, could merge on that green while the new head's checks were still queued. These reads now
  run every time; every other read still caches.
- `ccx vcs ship` and the stack ship no longer report a run cancelled for a newer push as a CI
  failure. Every job of yasyf/cc-context run 41994242680 was cancelled because a newer head
  superseded it, and ship printed "failed: vet, build, lint, test..." and "CI failed". A cancelled
  run now reads from the shared pull request cache, after the cancellation, the head of the open
  pull request on the shipped branch. When that head is no longer the shipped commit, ship prints
  `superseded by <head>` and watches the new head's runs instead. A run cancelled on the pull
  request's current head, or on a branch with no pull request, still fails the ship.
- `ccx vcs pr watch`, `ccx vcs pr status`, `ccx vcs status` and the ship gate no longer let a
  passing check run hide a failed one of the same name. A later run replaced every earlier run of
  its name, so on yasyf/cc-skills#3139 the watch printed green on two red heads and never printed a
  red line: at 5049100dd live-dashboard CI's newest `test` pass hid both of long-running CI's
  failed `test` runs, and at 66e5adfb6 long-running CI's `pull_request` pass hid its own failed
  `push` run. A run now replaces only an earlier attempt in its own check suite, or a run of its
  workflow cancelled for a newer one, so a re-run still clears a failure and a `cancel-in-progress`
  cancel still grades nothing. The REST fallback reads the head's workflow runs in place of its
  Actions check suites to learn each run's workflow.
- `ccx vcs ship` takes a long-lived branch with no pull request as trunk, as `ccx vcs stack rebase`
  does since #829, when the shipped branch's pull request is based on it. On cc-skills'
  `dashboard-fold-2b` lanes, a `ship --amend` without `--tip-only` replayed another lane's
  `dashboard-pages-needs`, below that line, onto the moved trunk and stopped in conflict. The ship
  now publishes onto the line's published head and leaves the line and every branch below it where
  they are.
- `ccx vcs stack rebase` rebases a pull request whose base is a long-lived branch with no pull
  request of its own, such as cc-skills' `dashboard-fold-2b`, onto that branch's published head
  instead of refusing it. The run takes the branch as trunk and leaves it and the branches gt
  records below it where they are. Before, every lane on such a line was refused once its base
  moved, with "dashboard-fold-2, dashboard-fold-2b, dashboard-pages-needs have no pull request, and
  stack rebase never opens one", and fell back to a raw rebase. A branch with no pull request that
  sits below one whose pull request is based elsewhere is still refused.
- `ccx vcs ship` waits out a Trunk `429` on its merge-queue read instead of failing after it has
  committed, which left a commit unpublished until someone reran the ship, as on
  Forge-AI/monorepo #50704. A queue read now retries on `Retry-After`, in seconds or as a date, or
  on a floor doubling from one second, with up to a quarter of jitter. It gives up with the `429`
  after five waits or two minutes of waiting, whichever comes first, and a `Retry-After` past two
  minutes fails at once. A Trunk `429` had waited only when it carried a whole-second `Retry-After`
  or said "rate limit", and then on GitHub's schedule of at least a minute and with no ceiling.
  `ccx vcs status` gives its queue read 20 seconds, so a limit shows as an error line there rather
  than a stall.
- `ccx vcs ship` names each failed hook in its summary, as `hooks failed: biome`, beside the hook
  output it already prints on stderr.
- `ccx vcs ship` runs its hook pass with mise locked in a repository that has a `mise.lock`, so a
  hook that installs its tools with an older mise no longer rewrites the lockfile into the commit.
- `ccx vcs ship --new-branch` from trunk on the native GitHub stack lane cuts the branch before the
  repository's hooks run, so a hook that refuses commits on trunk sees the branch the commit lands
  on. The lane had run the hooks on trunk and cut the branch after, so such a hook reported a
  failure on every ship though the commit landed on the new branch. Graphite's commit-before-move
  path cuts first too; a legacy Graphite `gt create` still cuts and commits in one call.
- `ccx vcs pr watch --job` grades the pull request's current head and names it, as
  `job <name> <state> on <head sha9>`. It had answered from a shared-cache record polled before an
  amend, so a check that passed on the old head read as passed on the new one while its run had
  not finished. The watch now reads only polls made after it began, and a head this machine's ccx
  pushed counts as the head before GitHub shows it. A check that never appears on the head reads
  absent and exits 1 after ten minutes, and a fresh head gets a minute for its workflows to
  register before a finished rollup without the check reads absent.
- `ccx code grep` and a structural `ccx code search` search the paths they can when one is
  tracked but outside a sparse checkout, and note the skipped path with the
  `git sparse-checkout add <dir>` that checks it out. One such path had refused the whole search.
  `ccx code read`, `ccx code outline` and `ccx code replace` still refuse that path, and now name
  the same command. A path tracked nowhere refuses as before. Given no path, `ccx code grep`,
  `ccx code search` and `ccx code replace` in a sparse checkout start with one note naming up to
  five tracked directories the checkout leaves out, since the search cannot see them.
- `ccx vcs ship` and `ccx vcs stack submit` keep a title or body an open pull request already has,
  warn on stderr, and replace them only with `--replace-pr-text`. A blank live body still fills
  without the flag. A ship from a parent's tree, meant for a child `ccx vcs stack new` cut elsewhere,
  had rewritten the parent's title and body.
- `ccx vcs ship` warns before a commit lands on a branch whose child another working copy holds,
  naming that tree, and `--dry-run` carries the same note. The commit still lands. A lane had
  committed a child's work to the parent from the tree `ccx vcs stack new` left on the parent.
- `ccx vcs stack new` ends with the tree that holds the child and the tree it left alone, as
  `<child> is in its own tree and this tree stays on <parent>; cd to it · <path>`, because a lane
  missed the earlier line and committed on the parent. The path stays the last thing printed.
- `ccx vcs ship` and `ccx vcs stack submit` warn and exit clean when a pull request's parent is a
  branch with no open pull request, such as a line branch. The push and pull request update had
  already succeeded, yet ship exited failed. A pull request already in a native stack is still
  refused, with its `--move` remedy.
- `ccx vcs ship --parent <line>` and `ccx vcs stack rebase` no longer replay a long-lived line's own
  commits when the local line branch trails its published head. A child's from point now moves up
  to what it shares with the parent's published head, and the dry run titles a new pull request from
  the child's own first commit instead of the line's. Lanes on `dashboard-fold-2b` hit conflicts in
  11 files and a title taken from another pull request.
- `ccx vcs ship` with a staged index names what it left out, as `left uncommitted N path(s): ...`.
  It commits exactly the index, so a lane's unstaged edit could miss the pull request with nothing in
  the output to say so. Nothing is swept, and the work stays in the working copy.
- `ccx vcs stack rebase --above` and every other run reading a parent from a pull request's base no
  longer plan a branch with no recorded parent revision from its merge base when that parent was
  rewritten since it was cut. Forge-AI/monorepo#49305 was replayed onto `dev`, and the dry run for its child
  would have re-applied 37 commits. The branch now replays from the furthest head the parent's
  local and remote-tracking reflogs remember it holding. The plan also prints how many commits each
  branch replays.
- `ccx vcs pr status` also applies the landed-while-unmerged read to a pull request Graphite or the native lane answers for, which is where Forge-AI/monorepo#49847 stayed `not queued` after the first fix.
- `ccx vcs pr status` reads an open or closed pull request as landed when its own squash `(#N)` is on the base
  branch and carries every change its head makes. Trunk can merge a pull request, report an error, and
  leave it open; the status read it as not queued with CI red.
- `ccx vcs ship` and `ccx vcs stack rebase`/`submit` refuse a lone fork off a native stack before anything moves, naming both pull requests
  and the next command, where it used to end in `native GitHub stack registration incomplete` after the push. The bottom of a fork stack
  no longer reads as incomplete.
- `ccx vcs prune` decides a squash landing from one `git ls-remote` of `refs/pull/*/head` and one walk of trunk, asking the API only about
  pull requests with no squash there, and names what it waits on: 213 s to 13 s on a checkout of 9,833 branches. A branch at a landed pull
  request's head now counts as landed under any name. Every delete goes in one `git update-ref` transaction, so a worktree behind trunk no
  longer refuses a branch merged to trunk.
- `ccx vcs gh` stops moving app reads onto the user's pool once that pool is under half its limit.
  A spent installation used to spend the user's own quota down to the 1,000 floor as well.
- `ccx vcs diff --budget` stops reading, classifying, rendering and masking once it has what the
  budget keeps. A worktree with 52 MB of untracked text took 30 s for a 4,000-token answer, and one
  with 625 changed files took 40 s; both now take under a second. The header counts the files left
  out, and its symbol counts exclude them.
- `ccx vcs stack submit` and `ccx vcs stack drop --repair` recover a pull request
  that GitHub closed when its merged parent's branch was deleted, even if it is
  still in the parent's native stack. GitHub refuses to change the base of a
  stack member, so the repair failed with HTTP 422 and left the deleted branch
  back on origin. The repair now takes the stack apart before it moves the base,
  then links the remaining open pull requests again.
- `ccx vcs merge --admin` merges past the merge queue on a repository your own
  account owns, from any checkout. A leftover Graphite config read as a `mixed`
  queue and blocked every merge on such a repository. On any other repository
  the command still refuses to skip a Trunk, Graphite or mixed queue, with or
  without `--admin`.
- **The semantic index builds for Windows again.** Its mapped cache called
  `syscall.Mmap`, which Windows doesn't have, so a Windows build of
  `internal/semsearch/index` failed from the release that mapped the cache. It now
  shares the per-OS mapping the owned answer index already uses.
- **A `ccx mcp` server only builds the semantic index of the checkout it started
  in.** The earlier guard checked the requested root, so a session started in the
  home directory could still pass `repo=` and cold-build another repository: one
  such build of a large checkout held 9 cores. A server started in the home
  directory or outside a checkout now builds nothing, and a server in repo A no
  longer builds repo B. A root with an existing index still answers from it,
  unrefreshed and with a note saying so. Otherwise the call errors before any
  model loads and points at `ccx code grep` or running `ccx code search` from that
  repository. The first root a client declares counts as where it started, and
  later moves don't change it. The `ccx` CLI is unchanged.
- **A cleanup proof no longer misses an edit its seed index hid.** The previous
  release copied the tree's last index with its skip-worktree and
  assume-unchanged marks, so an edit to a marked file read as clean. An index
  with a marked entry now seeds nothing, and the proof reads the tree from its
  saved `HEAD`. The proof also ignores repository settings such as
  `core.trustctime` and `core.checkStat` that would relax its stat check.

### Changed

- **`ccx vcs merge` merges only the head you name, and refuses a red check.**
  `--match-head-commit <sha>` is now required, and the merge refuses when the
  pull request's head is any other commit. One GraphQL read takes the head, the
  open pull requests below it in its native stack, and every check on each
  head, and a finished failing check on any pull request the merge would land
  refuses it. `--red-on-main <run>` lets it through when that GitHub Actions run
  on the default branch failed the same jobs of the same workflow. A stack
  member with open pull requests below it is refused unless `--with-downstack`
  says to land them together, and the report names each one it landed with its
  merge commit. A pull request outside any stack now goes through the plain
  merge API; a stack member still goes through the asynchronous one. `--admin`
  is refused on any repository your own account does not own. Lanes merging a
  stack member in a yasyf repository used to hand-roll `gh api` calls against
  `merge-async`, since `gh pr merge` refuses one.
- **A cleanup proof no longer writes a copy of each Git LFS file it reads.** The
  daemon's git children now run a clean filter built into `ccx`. It hashes the
  stream and returns the pointer `git-lfs` would, so an edit still shows as a
  mismatch, and `.git/lfs/tmp` stays empty. This removes about 211 MiB of writes
  per first proof of a monorepo tree; the 381 MiB read remains.
- **A job proves its tree at the cost of one read.** The scratch index now lives
  until the job is done and is refreshed before each `git status`, so a job's
  later proofs and resumes re-read only the files that changed.
- **A cleanup proof no longer re-reads every file of a tree whose index
  survives.** Proving a retired tree against its saved `HEAD` used an empty
  index, so `git status` hashed all tracked files and sent each Git LFS file
  through `git-lfs`: about 381 MiB read and 211 MiB written per monorepo tree.
  The throwaway index now keeps the stat data of the tree's last index.
- **`ccx vcs ship` and stack rebase read a branch head without paying for every
  remote ref.** `git ls-remote origin refs/heads/<x>` sends no ref prefix, so on
  a remote with 112,000 refs each read parsed all of them. These reads now pass
  `--heads`, which limits the advertisement to branches.
- **A repository with both Graphite and native stacks keeps one pull request
  cache.** The cache path hashed every branch's stack owner, so any stack change
  on the machine started an empty cache with its own poll. One drive made 1,275
  caches for one repository and refetched every pull request almost every pass.
  An empty cache also knew no lanes, so a rate limit could not fall back to REST
  and failed the read. Now one cache serves the repository, and a record polled
  before its branch changed owner no longer answers a read, so a converted branch
  still never shows its old stack or queue. Old caches under
  `prstate/providers/mixed-stack--*--<hash>` are unused from this release on.

- **Worktrees of one repository share one semantic-search index on disk.** Each
  worktree used to store a full private copy of its index, so the lanes of one
  repository held near-identical copies: 389 indexes took 46 GB on one machine,
  though only 1 in 11 of their chunks was distinct. An index is now a manifest
  over shared, immutable segments: the segment a sibling worktree already
  stored, plus a small overlay of the files this worktree changed. When the
  overlay or the base's unused part passes 10%, the worktree writes one fresh
  segment of its own. A new lane writes only its overlay instead of a full
  copy, and every lane maps the same segment files, so the kernel keeps one
  copy of their pages. Search results are unchanged: a load assembles the same
  corpus a full build of the tree produces. Pruning deletes a segment once no
  index names it and an hour has passed. The first search after upgrading
  converts each existing index without re-embedding.

- **Semantic search reads its index in place, so every session on a worktree
  shares one copy of it.** A loaded index used to be decoded onto each
  process's heap: on the monorepo's 281,362 chunks that was 1,267 MB per `ccx
  mcp` server after one search, and a 12.6 s, 1,838 MB load for every one-shot
  `ccx code search`. The index cache now stores chunk text as a binary blob and
  persists its BM25 postings, and a load maps the chunk, vector, and posting
  files read-only instead of reading them. Chunk contents and vector rows alias
  those mappings, so the kernel holds one copy for every process that searches
  the same index and can drop those pages under memory pressure. A server now
  holds 189 MB after its first monorepo search, 22 MB of it index and most of
  the rest the embedding model, and a one-shot search takes 2.4 s and peaks at
  352 MB. A query reads only its own terms' postings, and the ranking is
  unchanged. The first search after upgrading converts each existing index from
  the previous format without re-embedding anything.
- **An idle `ccx mcp` server gives back its embedding models too, not just its
  indexes.** A server that had run one semantic or web search kept each
  embedder's model memory for the rest of its life. On the monorepo, a server
  still held 370 MB 24 minutes after its last search, with its index long gone.
  Both embedders now release their WebAssembly instance after fifteen minutes
  without an encode, alongside the index, and the next search reloads it from
  the cached weights. The sweep runs every minute instead of every five, so
  sixteen minutes after its last search a server is down to 34 MB, with 8 MB of
  live heap.

### Added

- **`CCX_SEMSEARCH_CACHE` moves the semantic-search index cache to a directory
  of your choosing.** Every ccx process that sees it keeps its indexes there,
  whichever plugin launched it, so the CLI, cc-context's servers, and
  captain-hook's no longer each build their own index of the same worktree.
  Point it at a volume of its own to keep index writes and deletes off the
  system volume. The first search after setting it converts each worktree's
  index from the old location without re-embedding anything.

- `ccx vcs merge [<pr|branch>]` merges a pull request through GitHub's
  asynchronous merge API, which native stacked pull requests require and `gh
  pr merge` doesn't use. A stacked pull request merges together with every
  open pull request below it, and the report prints one line per pull request,
  bottom-up, with its merge commit. `--admin` merges directly and bypasses the
  rules the caller may bypass. Without it, GitHub's merge queue takes the pull
  request when the base branch has one. The command reads the repository's
  queue from a checkout of it and refuses, `--admin` or not, when that queue is
  Trunk or Graphite, which land their pull requests themselves. `--squash` is
  the default, and `--merge` or `--rebase` picks another method. A merge still pending after ten minutes
  stops waiting; rerunning the command resumes the same request.

- `ccx vcs fetch <branch>...` fetches remote branches into their
  remote-tracking refs, sharing one fetch among every worktree of the clone
  that asks at once. Callers queue on a lock in the git common dir, and one
  that was waiting when a fetch began takes that fetch's result instead of
  running its own; `--max-age 30s` also accepts a fetch begun within the last
  30 seconds. The trunk fetch behind `ccx vcs ship`, `stack submit`,
  `stack rebase` and `stack new` shares the same way, so concurrent lanes on
  one clone stop downloading and indexing the same trunk pack side by side.
- `ccx mcp` serves Go's runtime profiles on a socket only its user can open, at
  `<plugin data>/pprof/<pid>.sock`, so a server that has grown can be profiled
  where it runs: `curl --unix-socket <sock> http://ccx/debug/pprof/heap`.
- `ccx vcs stack submit --parent <branch>=<parent>` moves a branch and the
  branches above it onto a new parent and retargets its pull request, as
  `stack rebase --parent` already did. A native stack submit whose parent pull
  request is based on a branch with no open pull request left now names
  `stack submit --parent <branch>=<trunk>` as the way out, instead of failing
  with no remedy.

### Fixed

- **`ccx vcs ship` no longer commits when golangci-lint never ran.** A lint gives
  up after 5 seconds when another run holds its lock and exits 3, and ship
  reported `hooks failed` and committed with no typecheck. Ship now queues its Go
  lint passes behind one machine-wide lock, so 8 lanes shipping at once run one
  lint at about 130% CPU rather than 8 of them, and says when it is waiting. It
  retries a lock failure for up to 2.5 minutes, gives up on the queue after 8
  minutes, and stops with nothing committed when the hook exits with anything
  but a finding (a lock failure, a timeout, a load failure) or when prek fails
  before reaching any hook. `--no-verify` is the explicit way past. A commit with
  no Go file skips the queue.
- **A semantic-search index build can no longer take over the machine.** A
  first search of a large repository ran 8 chunking workers plus the embedder
  and the garbage collector at normal priority: one `ccx mcp` server held 9
  cores for minutes while it indexed a 41,000-file checkout. Semantic search now
  caps its process at 4 cores and 4 chunking workers, and macOS runs the build
  in the background band with throttled disk I/O. A search with nothing to
  index keeps normal priority. The first search of an unindexed repository takes
  longer on a busy machine.
- **Semantic search refuses to index the home directory or anything outside a
  checkout.** With no path, a search indexed the working directory, so a server
  started in the home directory walked everything under it. A root that is the
  home directory, holds it, or isn't inside a git or jj checkout now gets an
  error naming the fix, before any model loads.

- `ccx vcs ship` and `ccx vcs stack submit` no longer treat a branch only the
  remote holds as a parent. A ref pushed for its own reasons, such as a
  throwaway branch for a CI run, could refuse the ship when it sat at the
  branch's own commit, and could become the base of the new pull request when
  it sat below it. A branch with no local copy now counts only when `--parent`
  names it; `ccx vcs worktree add` of a pushed branch still adopts the pushed
  branches below it.

- `ccx vcs stack submit` records the heads it pushes in the same step as the
  push. It wrote its publication records only after posting the cci HEAD
  record and the pull request versions, so a run that stopped in between left
  its restacked heads on origin with no record naming them. The next run
  refused them with "holds commits this lane has never held", and the lane had
  to reset onto origin by hand. A head another lane pushed is still refused.
- `ccx vcs stack submit`, `stack rebase`, `stack restack` and `ship` treat a
  branch this working copy has checked out as this lane's, whichever lane cut
  it or opened its pull request. The checkout is read from the working copy's
  HEAD reflog, so a branch it checked out earlier counts too. A branch with
  another lane's name prefix, or one another live cci session claims, used to
  stay at its published head after this working copy took it over. The submit
  skipped the commits made on it here and pushed nothing for it. A branch
  another lane's working copy holds now is still that lane's.
- `ccx vcs stack submit` reads a pull request's parent from its native GitHub
  stack. When GitHub holds the pull request on an open member of the same
  native stack, that member is its parent, whatever an older submit record or
  gt says, unless `--parent` names another. A ship GitHub kept on trunk used to
  leave a record that made every later submit retarget the pull request onto
  trunk. The native stack refused, and the submit offered `--move`, which would
  have closed the pull request and opened a replacement.
- `ccx vcs stack new` tracks a parent that is in no native stack before it
  cuts the child, onto the nearest tracked branch below it in git ancestry or
  onto trunk. A child cut on a plain pull request branch used to leave that
  branch untracked, so the child's next restack refused the whole stack. The
  first adoption into an empty native catalog used to root a stack on such a
  parent instead, which then read as the trunk for every lane of the
  repository.
- `ccx vcs stack rebase` and `ccx vcs stack restack` track an ancestor no
  native stack holds, such as the base of an untracked branch's pull request,
  onto the nearest tracked branch below it in git ancestry, and record it
  there. They used to refuse with "gt state has no parent for …, the stack is
  unresolvable".
- `ccx vcs ship --tip-only` and `ccx vcs stack submit` follow a bot or merge
  queue restack of a stack. A branch may hold none of its parent's recorded or
  reflogged heads. Its own commits then start past its leading commits that
  copy the parent's, by patch or by author, date and message, and it is refused
  only when none of them do. After Trunk restacked a parent onto newer trunk, the
  next ship of its child used to refuse with "carries no head of … that gt or
  a reflog remembers". When a branch's remote head is an exact copy of its
  first commits on their new base, only the commits past that copy are
  replayed onto it, so the push fast-forwards the restack instead of
  overwriting it.

- A ccx process sending many GitHub requests at once, such as `ccx vcs pr
  status` over 150 pull requests, no longer times out on the shared quota
  ledger's lock. Its charges join one batch per lock hold instead of taking the
  machine-wide lock once per request, so a request no longer fails because its
  bookkeeping waited past the deadline.
- `ccx vcs ship --parent <branch>` moves neither the parent nor any branch below
  it. A parent line that sat behind trunk, with no pull request on its middle
  branches, used to be restacked and pushed by the ship's submit.
- A stack rebase no longer stops on a conflict in a `[[generated]]` path when
  the two sides changed hunks that do not overlap, as happens with a
  `merge=binary` generated schema. ccx merges the file three-way, stages it, and
  replays on; only overlapping changes stop for `ccx vcs stack regenerate`.
- `ccx vcs worktree rm` takes a worktree on a volume other than the cleanup
  daemon's state, such as one under `ccx.worktreeRoot`. Its job area waits in a
  private `.ccx-cleanup` folder at that volume's mount point, so the tree still
  moves by rename and is never copied.
- A pull request the Trunk queue holds no record of reads as not queued once a
  second read still finds none, instead of an unknown queue state that refused
  every push to it (`merge queue state of #N is unknown`). Trunk indexes every
  pull request it takes into its queue, so one it never indexed cannot be
  queued. Other providers re-read an unanswered pull request once and keep it
  unknown only when the second read is still empty.

### Changed

- New Git worktrees mint under `~/.claude/worktrees/<repo>/<lane>` unless
  `git config --global ccx.worktreeRoot <path>` names another pool; ccx never
  picks a pool from the volumes mounted under home. Stack conflict workspaces
  follow the same pool instead of preferring the cleanup daemon's volume.
- Lanes of a large repository can be sparse checkouts. With
  `git config ccx.sparseLanes true`, `ccx vcs worktree add` and full-history or
  caller-storage `ccx vcs stack new` lanes go sparse when `HEAD` tracks more
  than 5,000 files; without it they stay full checkouts. `--include` makes a
  lane sparse either way, and thin lanes stay sparse at any size. The cone is
  the caller's own sparse set, or root files alone, plus the tracked `.agents`
  and `.claude` directories and each directory
  `git config --add ccx.sparseInclude <dir>` names. `worktree add` gains a
  repeatable `--include <dir>`. A Go lane names its module with
  `--include go/<module>`. Both commands print the
  `git -C <path> sparse-checkout add <dir>` command that widens the lane, just
  before its path.
- `ccx vcs worktree rm --path` deletes an orphaned pool worktree in place
  instead of moving it to `~/.Trash`, after appending its path, the admin dir
  it named, and the time to `worktree-rm/orphans.jsonl` under ccx's cache. It
  accepts orphans in `~/.claude/worktrees` and the `ccx.worktreeRoot` pool.

- **A paused cleanup queue retires a worktree only after its HEAD rests for an
  hour.** The process scan cannot see an agent between commands, so a forced
  `worktree rm` of a tree its lane still used retired the registration within
  seconds and hid the tree from git while the lane kept committing. The job now
  waits until `HEAD` and its reflog have been still for an hour; a lane that
  commits meanwhile blocks the job as an identity change, and the registration
  stays. `cleanup status` shows `retires after <time>`.

- **A stack write posts one cci HEAD record for every pull request it moved.**
  `ccx vcs stack submit`, `restack` and `rebase`, and a Graphite-lane
  `ccx vcs ship`, post a single `cci post --kind head` carrying one
  `--head <repo>#<n>=<old sha>..<new sha> restack|replay|ship, range-diff
  <summary>` per moved pull request, instead of one record per pull request.
  Readers see one line, `HEAD <n> PRs: #<n> <short sha>, ...`, and every pull
  request's head, replaced head and range-diff verdict stay in the record's
  `fields.heads`. Needs cci with `--head`.

### Added

- **`ccx vcs stack submit --move <branch>` moves a pull request a native GitHub
  stack holds on another base.** GitHub keeps the base of a stacked pull
  request while another member is open, and its stacks API removes no single
  member, so a branch whose gt parent changed stayed stranded. `--move` opens
  a new pull request from the same head onto the gt parent with the old one's
  title, body and draft state, links it into the parent's native stack, and
  closes the old one with a comment naming the new one. On a native lane the
  stray-branch refusal names the command; no run moves a pull request without
  it.

- **`ccx vcs cleanup cancel <job-id>`** keeps a queued, waiting, or pending
  worktree. It verifies the tree, registration, `.git` link and the job's own
  lock, allows a `HEAD` that moved, writes the captured `gitdir` backlink back,
  removes the lock, and drops the job; the recovery ref stays.

- **`ccx vcs rebase [-C <dir>] [-c <name>=<value>]... -- <git rebase args>`**
  runs `git rebase` with the arguments unchanged and exits with its code. In
  a partial clone whose promisor remote filters blobs, it first fetches the
  blobs the rebase merges in one batch. Without that, git fetches them one
  commit at a time and writes a promisor pack for each commit. It reads the
  upstream, `--onto`, and branch from the arguments, and for `--continue` or
  `--skip` it reads the remaining picks from the rebase's todo list. A full
  clone fetches nothing, and a failed batch is logged as a warning before git
  rebase runs.
- **`--branch <tip>` on `ccx vcs stack submit` and `restack`** works
  `<tip>`'s stack from a detached HEAD, the state a working copy is left in
  when other working copies hold every branch of the stack. The run reads
  `<tip>` as the branch checked out here, replays without a checkout, and
  moves each clean working copy holding a moved branch onto its new head;
  `--all-lanes` takes in the branches they hold. Leases, queue checks and
  draft handling are unchanged. On a branch, `--branch` must name it.
- **`--evict-queued` on `ccx vcs stack submit`, `stack rebase`, and `ship`**
  moves and pushes a branch whose pull request sits in Graphite's merge
  queue, evicting it, where the run would otherwise keep it at its published
  head or refuse. The plan names each such branch "evicted from the merge
  queue", and every queue refusal and kept line names the flag. Use it when
  the queue is down or ruled out.
- **`ccx vcs stack repair-published-child --parent <trunk>`** records trunk
  as the checked-out branch's gt parent when its recorded parent is gone and
  its open pull request is already based on trunk. It needs no publication
  receipt, refuses a pull request based elsewhere or a local head that is not
  the published one, and pushes nothing.
- **`ccx vcs stack rebase --above <branch>`** replays only the branches
  stacked above `<branch>` onto its head. `<branch>` and every branch below it
  stay at their published heads, so a stack whose bottom Graphite moved after
  a parent landed restacks without moving heads that already carry approvals.
  A `<branch>` outside the checked-out stack, or one with nothing on it, is
  refused, and `--dry-run` shows the plan.
- **`ccx vcs gh` is the machine's GitHub gateway.** Every request ccx makes,
  and every gh run through `vcs gh`, is charged to its pool in one ledger
  shared by every process, under `CCX_CALLER`. A pool is an identity, app or
  user, and a resource, core, graphql, or search. A read whose pool is under
  1000 left before its reset is refused without calling GitHub. The refusal
  is one line starting `ccx: GitHub rate limit floor:` that names the reset
  and the top callers. `vcs gh` first serves a cached answer to the same
  read, then tries the user's pool. `vcs gh` now runs `gh api graphql` queries on the app's
  token, takes `--max-age` to answer an identical read from a shared cache,
  and runs writes other than merges and ruleset or branch-protection changes
  on the user's token. `ccx vcs auth status` prints each pool's remainder,
  reset, and top callers, and `--json` carries them as `pools`.

### Changed

- **`ccx vcs pr status` and `pr state` read through REST when GraphQL is
  rate-limited.** They used to serve the cached record marked stale until
  the next probe. They now read the stale pull requests through REST, and
  serve the cache marked stale only when REST is at its floor too.

### Fixed

- **`ccx vcs pr status` never serves a cached unknown queue state past the
  poll interval.** A record polled while Graphite did not answer read
  `unknown` for as long as `--max-age` allowed, so at 7:39 AM on Oct 31 a
  five-minute-old unknown made #46614 and #46618 look held in the queue when
  they were not. Such a record now stays fresh for 30 seconds, the cache's poll
  interval, and a later read polls again.

- **A queue read of a repository refuses outside a checkout of it.** `ccx vcs
  pr status`, `pr state` and `pr watch` with `--repo` pick the merge queue from
  the working checkout's `ccx.queue`. Run from `/`, as the landing desk ran
  under launchd, they read GitHub's merge queue and reported a PR Trunk was
  testing as `not queued`. They now stop with an error that names the
  checkout to run from.

- **`ccx vcs stack rebase` and `submit` adopt an untracked branch onto its
  open pull request's base on the native GitHub stack lane.** A branch
  checked out fresh from another lane's push, with `git worktree add -B
  <branch> origin/<branch>`, has no parent in this checkout's record, so
  both refused with `gt state has no parent for <branch>` and the lane fell
  back to a raw rebase. They now read the branch's open pull request and its
  native stack, as `ccx vcs ship` already does, put the branch and each
  untracked or stale branch below it on their native stack bases, and record
  them when the run starts. `--dry-run` records nothing. A branch with no
  open pull request is still refused.

- **`ccx vcs stack rebase --above <branch>` ignores a stale local copy of a
  branch it does not move.** A pushing `--above`, `--parent` or
  `--linearize` run keeps the named parent and every branch below it at
  their published heads. It still compared each one's local head against
  its remote first, so a stale local copy that another lane had since
  rewritten on the remote failed the run with `<branch> has diverged from
  origin/<branch>`, and the branches above had to be moved with a raw
  rebase and force-push. The run now reads every branch it does not move at
  its published head without comparing the local one, the way it already
  reads another lane's branch. Such a branch's local ref, when no working
  copy holds it, is moved onto its published head only when that is a
  fast-forward or a replay of the local commits; otherwise it is kept and
  named in the report, so a local commit the remote never had stays on it.

- **A stack submit retargets a pull request out of a dead native GitHub
  stack.** GitHub refuses to change the base of a pull request that sits in a
  native stack, so a restack that moved a pull request onto trunk after the
  rest of its stack had landed or closed failed with `422 Validation Failed:
  Cannot change the base branch because the pull request is part of a
  stack`, and the stack had to be unstacked by hand. When every other pull
  request in that stack is closed, merged or not, the submit now unstacks it
  before changing the base. A stack that still holds another open pull
  request sets the base itself, so the submit leaves the base where the
  stack has it, updates the rest, and prints a warning naming the base it
  kept, instead of failing the submit after the push.

- **A stack write moves the calling worktree's checkout with its branch when
  git no longer lists that worktree.** A removal the deletion queue has not
  run yet blanks the worktree's registration, so git stops listing it, but
  the tree stays at its path and still works. `ccx vcs stack submit`,
  `rebase` and `continue` run from such a worktree used to move the branch it
  holds onto the published head and leave its index and files at the old
  tree, which then read as uncommitted work. They now count the calling
  worktree as the branch's holder and move its checkout with the branch.

- **`ccx vcs ship` on the native GitHub stack lane reports why the native
  stack refused to record a branch.** When ship adopted an untracked branch,
  such as a new branch shipped with `--tip-only --parent <branch>`, and the
  native catalog refused the write, ship printed Graphite's advice, "gt track
  could not adopt ... pass --no-gt", and dropped the catalog's own reason.
  Ship now prints `ship: record <branch> in the native stack:` followed by
  that reason.

- **`cci who` can no longer hold a stack write indefinitely.** Each `cci who`
  that `ccx vcs stack submit`, `restack`, `rebase` and a Graphite-lane
  `ccx vcs ship` run to find their drive, lane and branch claims now gets
  20 seconds. A lookup that does not answer in time ends the write with an
  error naming the call, rather than waiting until someone kills the child.

- **A replay in a blob-filtered partial clone fetches its blobs in one
  batch.** `ccx vcs stack rebase`, `restack`, and `submit`, a Graphite-lane
  `ccx vcs ship` restack, and ship's rebase onto a moved remote branch used
  to let git fetch missing blobs as it merged each commit. That wrote one new
  promisor pack per replayed commit. Before the replay, ccx now fetches every
  missing blob at the paths the replayed commits touch, at each of those
  commits and at the new base, in one fetch. A full clone skips this. A
  prefetch that fails is logged as a warning, and the replay goes on and
  fetches what it still needs itself.

- **`ccx vcs ship` on the native GitHub stack lane reads each branch's parent
  from its open pull request's base in the native stack**, not from the local
  stack record. A record still naming trunk for a branch whose pull request
  sits on another stack member used to plan a restack of that branch onto
  trunk, carrying every file its real parent changed. Ship now records the
  branch on its stack base first, adopting a base this checkout never tracked,
  and `--dry-run` plans from the same read and names each record it overrules.
- **`ccx vcs ship` on the native GitHub stack lane tracks an untracked branch
  on its open pull request's base.** A branch cut from another lane's push
  names no branch this checkout tracks among its commits, so ship recorded it
  on trunk, and the restack and submit replayed the other lane's commits into
  it and retargeted its pull request onto trunk. A base that is not a local
  branch now refuses with the fetch that fixes it, in `--dry-run` too.
- **Publishing a stack records the fork point of a branch already on its
  published head.** A branch a rebase outside ccx had already put on its
  parent's new head kept its old recorded fork point, because publication
  advanced the fork point only for a branch whose ref it moved. The next
  rebase then counted the parent's commits as the branch's own and refused
  with "would replay N commits but owns M".
- **`ccx vcs stack drop` on the native GitHub stack lane drops a branch out of
  a native stack.** GitHub refuses to change the base of a stack member, so the
  first retarget failed with HTTP 422. Drop now unstacks each native stack
  holding a pull request it moves or closes, retargets, links the members that
  stay open into a new stack, and only then deletes the branch.
- **`ccx vcs ship --new-branch` on the native GitHub stack lane stacks the new
  branch on the branch it was cut from.** The native create recorded it on
  trunk at its merge base, so the next restack and submit carried the parent's
  commits into the new pull request and opened it against trunk.
- **`ccx vcs ship` derives a title above a rewound parent.** A branch cut
  while its parent held the branch's commit, after the parent was reset and
  force-pushed below it, refused with "holds no commit above <parent>": the
  direct submit read gt's recorded parent revision, the branch's own head.
  The submit now takes the commits above the parent's live head, as
  `stack rebase` already did, and says so.
- **`ccx vcs stack continue`, `abort`, and `rebase` finish while the cleanup
  queue is paused.** They used to fail handing the conflict workspace to the
  paused queue, leaving the run stuck. They now finish the run, leave the
  workspace on disk, and say in one line that `ccx vcs worktree rm --path`
  queues its removal for `ccx vcs cleanup resume`.
- **Every branch delete and move sees a worktree moved out of git's
  registry.** Some worktrees have their administrative directory outside
  `.git/worktrees`, with the `.git` file pointing at the new place. Each one
  now holds its branch everywhere ccx reads holders, not only in
  `ccx vcs prune`. `ccx vcs stack drop` refuses to delete such a branch,
  the shared-branch check sees it, and prune's report names each merged
  branch it kept because a worktree has it checked out.
- **`ccx vcs ship` never opens a pull request with no body.** On the
  graphite lane, a shipped branch with no pull request yet opened one with an
  empty description when its first commit carried no body and no
  `--pr-body-file` was given. Ship now refuses before the push, naming
  `--pr-body-file`, and `--dry-run` reports the same refusal. Updating an
  existing pull request without a body flag still goes through.
- **`ccx vcs ship --parent` replays only the branch's own commits.** A branch
  cut from a newer trunk than its new parent's base carried trunk commits the
  parent lacks, and ship counted them as the branch's own and replayed them
  onto the parent. The replay now leaves out every commit the remote trunk
  holds, joining a pushing ship's trunk fetch first, and refuses, naming them,
  when such commits sit among the branch's own.
- **`ccx vcs prune` keeps a branch an unregistered worktree still has out.**
  A worktree whose administrative directory was moved out of
  `.git/worktrees`, with its `.git` file pointing at the new place, is gone
  from `git worktree list`, so git no longer refuses to delete its branch and
  prune deleted it when it was merged, leaving the worktree on an unborn
  branch. Prune now reads every administrative directory under the common dir
  whose worktree points back at it and names its branch as held.
- **A stack rebase that settles while the cleanup queue is paused queues its
  conflict workspace's removal.** `stack continue` and `stack abort` used to
  leave the workspace in place and drop the run that named it, so nothing
  removed it after `resume`, and the next conflict on the same branch opened
  `conflict-<branch>-2`. They now record a `pending` removal, as
  `worktree rm` does, and `resume` removes the workspace.
- **`ccx vcs ship --branch` adopts a head origin moved to that the branch
  already holds.** After a raw force-push by URL left `refs/remotes` behind,
  ship refused with "origin's <branch> is at X, not the Y this repository last
  saw". When the local branch holds origin's head, ship now takes that head as
  the lease and prints what it adopted. A head with commits the branch lacks is
  still refused.
- **`ccx vcs ship --expect-remote` names the condition it is missing.** One
  message covered a missing `--no-commit`, `--no-push`, a jj checkout, and the
  graphite lane, so a `--no-commit` run on the graphite lane read as if
  `--no-commit` were absent. Each case now has its own message; the graphite
  one says to pass `--no-gt`.
- **`ccx vcs stack submit` adopts an equivalent restack that lands mid-push
  instead of force-pushing over it.** When Graphite restacked a branch onto the
  same base between the plan and the push, the stale-lease retry pushed the
  run's own commit back over the remote's, an identical tree that cancelled the
  CI build the remote head had started. A remote head on the run's base with
  the run's tree now becomes the branch's published head: the receipt, the
  Graphite submit, and the local branch all move to it, and nothing is pushed.
- **`ccx vcs ship` on the graphite lane no longer reads a stale `REBASE_HEAD`
  as a rebase in progress.** Git leaves `REBASE_HEAD` behind after a finished
  `git rebase --onto`, so ship refused with "a rebase is in progress". The
  check now keys on the `rebase-merge` or `rebase-apply` directory, as the git
  lane's already did.
- **`ccx vcs ship`, `push`, `restack`, and the stack write verbs refuse a
  branch a second working copy also holds**, naming every holder. A branch
  checked out twice past `git worktree add --force` let a write from one copy
  publish the head the other had moved it to.
- **`ccx vcs ship` and the stack verbs no longer stall on a repository with
  thousands of worktrees.** Finding which working copy holds a
  branch ran `git worktree list`, which resolves every checkout's HEAD and took
  over 20 seconds per call on a repository with 2,700 worktrees, several times
  per ship. The holders are now read from each worktree's admin dir under the
  common dir, which takes a fraction of a second.
- **`ccx vcs ship --tip-only` ships over an ancestor whose landed pull request
  is followed by newer commits.** The ship moves no ancestor, yet it refused
  over one far below the tip that another lane kept committing to after its
  pull request landed. Such an ancestor now stays live at its published head,
  and the tip ships onto its parent.
- **`ccx vcs ship`, `ccx vcs stack submit`, and `ccx vcs push` refuse to
  push a stacked branch off its parent's current head.** When another lane
  rebased and pushed a parent, a child pushed on the parent's old head opened
  a pull request carrying the parent's replaced commits, and a review bot that
  grades a stacked pull request against its parent parked it waiting for a
  restack. Before pushing, each branch whose parent has an open pull request
  must now hold that parent's head: the one the same push moves it to, or else
  the one the remote holds, read with `git ls-remote`. A branch off it is
  refused, naming the parent's pull request and head and `ccx vcs stack
  rebase`, which replays it. `--tip-only` refuses the same case it used to
  push as "kept <tip> on <base> though <parent> moved"; `--tip-only
  --restack` replays the tip onto that head.

- **`ccx vcs pr status` says what the review bot did instead of "review
  required".** A review bot that holds a pull request concludes its
  `ai-review` check run neutral and posts no approving review, so GitHub's
  decision stays review required, which read as the bot still reviewing. The
  approval column now reads the bot's newest run on the head: `bot held: 2
  blocking; security: high`, `bot waiting for restack`, `bot reviewing`, or
  `bot not run`. The run's title rides on the poll the cache already makes, so
  nothing new is fetched.

- **A restarted or upgraded cleanup daemon inspects again a job an earlier
  one gave up on.** A job blocked on a transient inspection retries on its
  own six times, then waits for `ccx vcs cleanup retry`. That count spanned
  the job's whole history, so a job that ran out of retries under an older
  daemon stayed blocked after the upgrade that fixed the failing inspection.
  Jobs blocked on a system daemon's descriptor the kernel would not resolve,
  fixed in 0.78.23, never retried. The count now starts when the daemon
  loads its journal, so a new daemon retries each such job and the queue
  drains once any pause or hold lifts.

- **`ccx vcs ship` refuses a commit onto a queued branch before committing.**
  On a branch whose pull request sat in Graphite's merge queue, ship cut the
  commit first and only then refused to push it, leaving an unpushed commit on
  the queued branch to reset by hand. Ship now asks the queue before the
  commit forms, refuses with the working copy untouched, and names
  `--new-branch` for stacking the change on top instead.
- **Ship and stack submit take the commits above a rewound parent.** A
  branch cut while its parent held a commit, after which the parent was reset
  below that commit, read as an empty lane: gt had recorded its parent
  revision at the branch's own head. The run left it out, and a ship naming
  it in `--pr-title` refused with no reason, whether the parent was open,
  queued, or landed. The run now takes the commits between the parent's head
  and the branch's as the branch's own, as `gt track --parent` would record
  them, and says so. A `--pr-title` or `--pr-body-file` refusal for a branch
  the run still leaves out now carries the reason.
- **`ccx vcs stack submit` moves a pull request off its segment base itself.**
  When Graphite still recorded a pull request on ccx's segment copy of its
  parent after the fresh-head republish, the refusal named two commands to
  run by hand from the working copy holding the branch. The submit now sends
  Graphite that pull request's published head on its real parent and deletes
  the segment once GitHub shows it moved. It pushes no branch and switches no
  working copy, so a branch another working copy holds is repaired too. When
  Graphite's stack cap still refuses the parent, the segment stays and the
  refusal says so. The hand commands remain only for a pull request whose
  head no longer holds its parent's published head.

- **`ccx vcs ship --branch <b> --tip-only` ships a pull request Graphite
  parked on `graphite-base/<n>`.** After a parent lands, Graphite moves a
  child's pull request onto a temporary `graphite-base/<n>` branch. A ship
  of that child with `--branch` refused with "ship it once Graphite moves it
  back, or from a working copy holding it", so lanes shipped from the
  worktree holding the branch instead. It now pushes the branch and moves
  `graphite-base/<n>` to the branch's base in the same atomic push, as a
  ship from the holding worktree does, and Graphite moves the pull request
  back onto its parent.

- **`ccx vcs worktree add` mints beside a clone that itself sits in the
  worktree pool.** A repository whose only clone was made as
  `~/.claude/worktrees/<repo>/<lane>` named its pool after that lane, so every
  worktree cut from it landed under `~/.claude/worktrees/<lane>/`. A main
  checkout inside the pool now names the pool after the directory above it.

- **`ccx vcs pr status` answers from the shared poll again, not over REST.**
  On a repository with 104 pull requests and 46 lane prefixes asked for, the
  shared poll's first GraphQL query carried the trunk, every prefix search,
  and 40 pull requests. GitHub answered it with a 502 after 11 seconds, so the
  poll failed and every reader in the next 30 seconds read its pull requests
  one by one over REST. A reader that lost the race to claim the poll also
  slept until the poll after it was due, past its own 30-second budget, and
  read over REST even when the claimed poll succeeded. The poll now sends
  pages of at most 20 pull requests and prefixes, four at a time: one page of
  20 takes about 4 seconds where one of 40 took 9. A reader that lost the
  claim checks every second and takes the claimed poll when it lands, however
  much of its own budget it spent waiting for its turn.

- `ccx vcs ship` watches each CI run with `gh run watch --interval 60` instead of gh's 3-second default. A ship's 15-minute watch now costs about 30 GitHub reads per run, down from about 600, and reports a finished run at most a minute late.
- **`ccx vcs ship` outside the graphite lane bases a new pull request on the
  branch it was cut from, even after that branch moved on.** A branch cut from
  an open pull request's head opened its pull request against trunk once the
  parent gained a commit, because no remote head was an ancestor any more, and
  the new pull request proposed the parent's commits as its own. When no
  remote head is an ancestor, ship now bases the pull request on the remote
  branch holding the nearest of the branch's commits trunk lacks.

- **`ccx vcs pr status` fails a row it cannot read, never the whole run.** A
  run over many pull requests failed outright when the GitHub App's GraphQL
  answered NOT_FOUND for some of them, and the cache dropped their records as
  gone. A pull request GraphQL cannot resolve is now read over REST with the
  user's token before it counts as missing, and its row says `via the user's
  token, app-refused`. A pull request still unread, or one Graphite has no
  record of, prints as an `unread` row with its reason, and the run fails only
  when it read none.

- **A refused `ccx vcs ship --parent` puts the branch back.** Ship moves the
  branch onto `--parent` before the stack rebase plans the push. When that
  plan refused, for instance on a landed ancestor holding commits past its
  landing, the branch stayed replayed onto the parent's local head, and gt
  recorded it there. The refusal now resets the branch, its working copy, and
  its gt record to where they were before the move. A commit ship made on top
  of the moved branch stays, and the refusal names the head the branch had
  before the move.

- **`ccx vcs ship` opens a rate-limited pull request over GraphQL.** GitHub
  meters REST writes apart from GraphQL, so a secondary rate limit can refuse
  the REST create while GraphQL has room. Ship used to wait the limit out and
  then fail after the push. It now sends the create to GraphQL's
  `createPullRequest` at once, with the same head, base, title, body and draft
  flag. The summary ends `over GraphQL` whenever a create or a restate took
  that path.

- **A stack submit names the hand repair for a pull request left on its
  segment base.** When Graphite still recorded a pull request on ccx's
  segment copy of its parent after the fresh-head republish, the refusal named
  the segment and stopped. It now also gives the two commands that record it
  on its real parent and delete the segment: `gt track --parent <parent>`,
  then `ccx vcs ship --tip-only --no-commit` from the working copy holding it.

- **`ccx vcs stack rebase` drops a closed Graphite parent this clone has no
  branch for.** Graphite can stack a lane's pull request on a branch whose own
  pull request closed without merging. When this clone never fetched that
  branch, the run planned the lane onto trunk from its merge base. That base
  carried the closed parent's commits along, so the run moved nothing. The run
  now fetches the closed parent, drops it from the stack, replays the lane
  onto trunk from the closed parent's head, and retargets the lane's pull
  request onto trunk.

- **A stack submit moves a branch onto its published head when the trees
  match.** A submit that re-committed a checked-out branch with a tree
  identical to the local head kept the local ref and reported "its published
  head carries other changes" whenever the source range held a merge or a
  stale base, leaving the lane to move each ref by hand. A published head
  whose tree equals the local head now always counts as replaying it, so the
  local branch moves to it.

- **`ccx vcs ship --tip-only` ships over an unpublished ancestor below its
  parent.** A tip-only ship refused when any ancestor down to trunk had no
  remote branch, naming it as the head the tip ships onto (`--tip-only ships
  onto <grandparent>'s published head, and the remote has none`), though the
  tip ships onto its parent's published head alone. Only that parent, or the
  branch below a landed one, must be published now; an unpublished branch
  further down stays at its local head, unpushed.

- **A stack submit re-run from the same worktree resumes its own saved run.**
  A submit that saved its replays and then refused, for instance because
  Graphite was still restacking after a parent landed, left its run behind,
  and a re-run from the same lane within five minutes refused with "already
  in progress" until someone ran `ccx vcs stack continue` or `abort`. A
  submit or rebase from the worktree that started an exited run with no
  conflict now resumes it as `continue` would, keeping its replays, and
  prints `resuming this worktree's saved stack rebase of <roots>`. A run
  another worktree started, one whose process still runs, or a pushing run
  met by a `--no-push` rebase refuses as before, and the refusal now names
  the worktree that started it. The
  saved-run notice names the branches the run writes rather than its stack
  roots, which read as if the submit were rebasing other lanes' branches.

### Added

- **`ccx vcs cleanup hold` gives an operator a maintenance hold that `resume`
  cannot lift.** A host-maintenance operator paused the cleanup queue, and an
  unrelated Claude session running as the same user cleared the pause three
  times with a plain `ccx vcs cleanup resume`. `hold acquire --id <id> --reason
  <text>` now stops the queue at the same points a pause does, and returns once
  the deletion in flight has parked. While the hold stands, the daemon refuses
  every `resume`, including one from an older ccx, with an error naming the
  holder and the reason. Only `hold release --id <id>` with the same ID lifts
  it, and it lifts the hold alone: a queue paused before or during the hold
  stays paused. A repeat `acquire` with the same ID changes nothing, and
  another ID, a wrong release, or a release with no hold fails and changes
  nothing. The hold is journaled in the pause switch, survives a restart or an
  upgrade, and never expires. The daemon logs every acquire, repeat, release,
  and refusal with the caller's process, version, and parent. Every existing
  reply keeps its shape: `cleanup status` from any ccx reports a held queue as
  paused, and only the new read-only `hold status [--json]` names the holder.

- **Stack writes post a cci HEAD record for each pull request they push in a
  drive.** `ccx vcs stack submit`, `restack` and `rebase`, and a Graphite-lane
  `ccx vcs ship`, now post `cci post --kind head` for every open pull request
  whose head the push moved. The record reads `HEAD #<n> <new sha> (was <old
  sha>): restack|replay|ship, range-diff <summary>`, where `restack` means
  every commit is patch-identical to the old head and `replay` means some
  changed. The summary counts the identical, changed, added and dropped
  commits. A session is in a drive when `CCI_DRIVE` and `CCI_LANE` name one,
  or when `cci who` lists this session's agent with a drive and a lane.
  Outside a drive nothing is posted, and a failed post only warns.

- **`ccx vcs ship --tip-only --restack` replays only the tip onto its
  parent's published head.** A tip-only ship keeps the tip on its base when
  the parent only moved past it, and its report said nothing about it, so a
  lane that wanted the parent's new commits under its branch had no verb
  short of a whole-stack ship. The report now names the kept base, and
  `--restack` alongside `--tip-only` replays the tip onto the parent's
  published head while every ancestor stays where it is.

- **`ccx vcs push --branch <name>` pushes a detached HEAD as a branch.** A
  working copy whose branch another working copy has checked out sits on a
  detached HEAD, where push refused. `--branch` names the branch to move, and
  push grades and pushes HEAD as that branch the way it pushes a checked-out
  one, leaving the local branch for the working copy holding it. On a branch,
  `--branch` must name that branch.

- **`ccx vcs pr state --max-age <duration>` accepts older cached records.**
  A record polled within the given age answers the read, where the default
  is 30 seconds. A caller that reads every few minutes no longer waits out the
  next shared poll, which takes 10 to 30 seconds on a busy machine. A record
  older than the age polls as before.

- **`ccx vcs ship` and `ccx vcs stack submit` claim their pull requests in
  cci.** In a Claude Code or Codex session with `cci` on the PATH, each pull
  request the Graphite submit or ship's pull request step opens is claimed
  with `cci claim --pr <n> --rel opened`. Each one they update is claimed
  with `--rel updated`. `cci who --pr <n>` then names
  the session without the agent remembering to claim it. Without `cci` or a
  session nothing runs, and a failed claim only warns.

- **`ccx vcs pr recreate <n>` replaces a pull request Graphite no longer
  tracks.** When Graphite's stack record for an open pull request still holds
  pull requests that already landed, the merge queue reads it as untracked,
  and neither a fresh head nor a close and reopen clears the record, as on
  monorepo #33428 and #33116. The command closes the pull request, opens a
  fresh one on the same branch through Graphite with the same title, body, and
  draft state plus a `Replaces #<n>` line, copies its labels, and links the
  old one to it. When
  Graphite opens nothing, the old pull request is reopened. The `stack submit`
  refusal for such a pull request now names the command for each one.

### Changed

- **A pull request state poll runs to its own one-minute deadline.** A read
  that waits out the 30-second interval between polls used to claim the next
  poll with almost none of its 30-second budget left. The poll then died at
  the read's deadline without recording anything, so the next reader waited
  too, and nearly every `ccx vcs pr state`, `pr status`, and `pr watch` call
  on a busy machine paid 30 seconds and then read through REST. The claimed
  poll now runs on its own deadline, and the readers that share it read the
  cache.

- **The guard pack warns where it used to block, and lets the command run.**
  A recursive or directory `grep` or `rg` whose flags `ccx code grep` cannot
  express (`-v`, `-c`, `-o`, `-P`, a second `-e`, a `sudo` wrapper) now runs
  raw instead of being refused; the clean rewrites stay. A search into session
  transcripts or dependency source, a `cat` of a root manifest, an `ls` of a
  workspace or module-cache root, an edit to a cc-guides rendered artifact, a
  whole-page `WebFetch`, a full re-read of an unchanged file, and an `ls -R`
  the rewrite cannot splice all run as written. Each kind carries a one-time
  note per agent naming the bounded alternative. These notes never
  pre-approve the tool call.

- **Large `Read`s and patch reads are no longer cut down.** An unbounded
  `Read` of a large text file reads the whole file, with a one-time note
  naming `ccx code read --section`, instead of being trimmed to its first
  100 lines. `git diff`, `jj diff`, `git show`, and `git log -p` print their
  patches instead of being swapped for `ccx vcs diff`, `show`, or `history`
  summaries; the first one an agent runs notes that those commands give
  bounded per-file summaries. The `git worktree remove` block is unchanged.

### Fixed

- **`ccx vcs ship --branch <name> --tip-only --no-commit` ships a branch
  another working copy holds.** Ship refused `--branch` with `--no-commit`
  outside jj and could submit only the branch checked out where it ran, so a
  branch pinned in another worktree, `--no-checkout` included, needed a
  second worktree just to run ship. In the graphite lane, that combination
  now pushes the named branch under its lease and submits its pull request,
  with `--pr-title`, `--pr-body-file`, and `--parent` applying to it, from
  any working copy, without checking it out. Uncommitted changes in the
  working copy ship runs from no longer refuse it, since they are not part
  of that branch. It pushes that branch alone, leased on the remote head
  read together with its local head, and refuses instead of pushing a parked
  `graphite-base` branch or moving another working copy's checkout.

- **`ccx vcs stack rebase`, `stack continue`, `stack submit` and `ship` push
  a pull request Graphite does not track instead of waiting on its REBASING
  status.** A branch past
  Graphite's stack cap, which Graphite has no record of or recorded only on
  its segment base, kept reading REBASING after a parent landed, and no
  restack of Graphite's ever settled it, so every run refused until the
  branches were rebased and pushed by hand. The REBASING check now covers
  only the pull requests Graphite tracks; the rest are rebased locally and
  pushed under their lease. A branch's no-record mark clears the moment
  Graphite records a submit of it, and a mark older than a submit Graphite
  recorded counts as stale. A lease a push by other hands broke now names the
  head that push left on origin and says to abort and rebase again, since
  `stack continue` republishes under the same lease.

- **`ccx vcs ship --tip-only` ships past another lane's stopped stack
  rebase.** A tip-only ship whose tip needed no replay claimed the stack's
  bottom branch, so a rebase another lane had stopped on a conflict anywhere
  above that bottom refused it. A tip-only run now claims only its tip, as
  its help already said: it reads each ancestor at its published head and
  locks none of them.

- **`ccx vcs stack submit` keeps the branch checked out here when another
  working copy holds it too.** A branch checked out in this working copy and
  in another one counted as the other lane's, so a submit from a takeover
  worktree skipped every branch of the stack. With nothing left as its own,
  the run fell back to the whole stack and pushed the other lanes' parent
  and child it had just printed as skipped. The branch checked out here is
  always this run's own. A branch two working copies hold keeps its local
  head when the run publishes a rebase of it, since moving the shared ref
  would leave one of them on stale files.

- **`ccx vcs worktree rm --path` removes a worktree of any repository, from
  any directory.** Run from a checkout of another repository, it refused
  with "is a working copy of <repo>, not of this repository". It now
  resolves the repository from the worktree's own `.git` file.

- **`ccx vcs pr status` over many pull requests gives each page its own
  deadline.** A read of 97 pull requests failed every landing pass: the
  shared poll had one 30-second deadline for all of its pages, and the REST
  fallback spent its single 20-second deadline on the Graphite reads before
  reading any pull request. A reader now waits one budget per page of 40,
  the poll it claims runs one budget per page, and the REST fallback gives
  each pull request its own 20 seconds.

- **`ccx vcs pr status` reads many pull requests in parallel.** The REST
  mergeability read and the Buildkite skip proof now run eight pull requests
  at a time instead of one after another. One call for 96 pull requests took
  153 seconds. Graphite's queue record and mergeability reads each get their
  own 10-second deadline, so a slow queue read no longer leaves the poll with
  no mergeability.

- **`ccx vcs stack submit` keeps a branch below another lane's at its published
  head, even when no working copy holds it.** Below the checked-out branch, a
  branch under one another lane holds or claims now stays at its published
  head, and so, once `--include` names branches, does every branch under the
  lowest one the run names. Each is named on stdout with the `--include` that
  takes it in. Before, a branch nobody had checked out read as the run's own,
  so a submit from the top of one lane planned to replay and force-push another
  lane's branch sitting under branches the same run kept, and lanes held it off
  with a `--no-checkout` worktree. A branch never pushed still publishes as
  before.

- **`ccx vcs stack submit` keeps a published parent no working copy holds.**
  A parent the run reaches only through a member's publication receipt is
  kept at its published head unless `--include` names it or a working copy of
  this lane holds it. Before, such a parent was replayed and force-pushed
  whenever no working copy had it checked out, which reset another lane's
  pull request, and lanes held it off with a `--no-checkout` worktree.

- **A branch Graphite caps is recorded on a segment base instead of left on
  GitHub alone.** When Graphite refuses a branch with "Only opening PRs for
  the first 50 branches in the stack", `ccx vcs stack submit` and `ship` push
  `ccx-segment/<branch>`, a copy of the parent's head, and submit the pull
  request onto it. Graphite records the pull request as the bottom of a stack of
  its own, and no landing deletes its base, so GitHub never closes it when the
  parent's branch goes. Each later submit moves the segment with the parent,
  tries the real parent first, and deletes the segment once Graphite records
  the pull request there. A pull request Graphite refuses even on its segment
  stays open there through GitHub, and the run fails naming each one. Before,
  such a pull request sat on its real parent through GitHub alone, and the
  parent's landing closed it.

- **`ccx vcs stack submit` and `ship` move a pull request Graphite has no
  record of onto its planned base.** When Graphite refuses a branch whose open
  pull request already carries the pushed head but sits on a stale base, ccx
  retargets that pull request's base through GitHub, marks the branch as
  untracked by Graphite, and prints a warning to re-run `ccx vcs stack submit`
  after each parent lands. Before, the run refused, and lanes retargeted the
  base by hand with `gh pr edit --base`.

- **`ccx vcs stack rebase` and `stack submit` restack under another lane's
  parent that conflicts with trunk.** A branch the run publishes onto a parent
  kept at its published head, which conflicts with trunk, now draws a stderr
  warning naming the files and the fix, and the run publishes it onto that
  head. Before, only a `--parent` run warned; every other run refused and
  asked for `--include`, which rewrites the other lane's branch, so lanes fell
  back to a raw `git rebase --onto`.

- **A branch past Graphite's stack cap still gets its pull request.**
  Graphite refuses to open or update pull requests for branches past the
  first 50 of a stack, counted from trunk, so no narrower submit gets a
  branch past it. `ccx vcs ship` and `ccx vcs stack submit` stopped there,
  after the push, and lanes opened the pull request by hand. They now open it
  through GitHub with the carried title and body, or move an open one onto
  the planned base. The run says Graphite has no record of it, and
  `ccx vcs stack list` marks the branch "needs stack submit" until a submit
  Graphite records clears the mark.

- **A push moves the remote-tracking ref of every branch it pushed.** In a
  clone whose fetch refspec maps only trunk, git leaves
  `refs/remotes/origin/<branch>` where the last fetch put it. After
  `ccx vcs push` force-pushed a stack, a later `ccx vcs ship --tip-only` of a
  child read the parent's pre-push head there and refused with "own commits
  do not replay onto ... cleanly". `ccx vcs push`, `ccx vcs ship` and
  `ccx vcs stack submit` now record each pushed head in its remote-tracking
  ref in every clone, which only thin stores did before.

- **`ccx vcs stack submit` says when it leaves a saved rebase behind.** A
  submit that saved its rebase state and then returned on an error or a
  SIGINT or SIGTERM used to exit with the state still on disk and no word
  of it. The next submit then refused over that run, and `continue` published
  the old plan. It now names the saved run's directory on stderr with the
  `ccx vcs stack continue --stack` and `ccx vcs stack abort --stack` commands
  that finish or drop it. A run stopped on a conflict keeps its own message.

- **Adopting an untracked branch onto trunk measures against the remote
  trunk.** `ccx vcs ship` in the graphite lane replayed an untracked branch's
  own commits onto the local trunk ref whenever that ref was not in the
  branch's history. A local trunk left behind origin, or carrying commits
  origin never got, became the branch's new base, and a pushing ship
  force-pushed it there while reporting the old base kept. It now finds the
  branch's own commits against, and replays them onto, the remote-tracking
  trunk, and falls back to the local trunk only when no remote trunk ref
  exists.

- **`ccx vcs stack rebase --parent <child>=<parent>` follows a parent that
  conflicts with trunk.** When the parent is another lane's branch kept at its
  published head and conflicts with trunk, the run replays the child onto that
  head, pushes it, and prints one warning naming the conflicting files and
  `ccx vcs stack submit` from the parent's working copy as the fix. Before, it
  refused and offered only `--include <parent>`, which rewrites the other
  lane's branch. A child that conflicts with its parent is still refused.

- **`ccx vcs pr status` no longer calls a redundant-in-stack skip green.**
  Graphite's CI optimizer lets a Buildkite pipeline pass a pull request in a
  few seconds when a pull request stacked above it will run the full build.
  The status reported that skip as `ci green` even when the pull request it
  deferred to was closed or red. The poll now records each status's target
  URL, and `pr status` reads a passed Buildkite build with
  `BUILDKITE_API_TOKEN`. A build whose jobs say it was redundant within its
  stack is graded by the pull request stacked on it: its full build must pass
  on a head that contains this one, reported as `ci green: full run on #N`.
  A closed, red, or missing child reads `ci unproven: redundant skip, no full
  run`, which blocks the verdict as `ci-unproven`.

- **A cci claim covers every agent of the session that made it.** ccx 0.79.46
  matched a claim to the caller by session and agent id, so a subagent of the
  claiming lane, such as the one that ships its pull requests, read the lane's
  own branches as another lane's and kept them at their published heads. A
  claim now belongs to its session, and any agent in that session submits the
  branch.

- **`ccx vcs stack submit` keeps a branch another lane owns at its published
  head even when no working copy holds it.** A submit from the top of a stack
  replayed and pushed the lower branches of another lane whenever none of that
  lane's working copies had them checked out, and collided with that lane's
  own rework. `ccx vcs ship` and `stack submit` now claim the branch of each
  pull request they open in cci, and `stack submit` and `stack rebase` treat a
  branch another live session claims as that session's lane's. When a branch
  the run publishes no longer applies on such a parent's published head, the
  submit refuses before any push, naming the owning lane and
  `ccx vcs ship --tip-only`.

- **Each aborted stack rebase keeps its resolved commits under a name of its
  own.** `ccx vcs stack abort` named the kept refs after the run's state
  directory alone, so a second aborted run of the same stack overwrote the
  first run's `refs/ccx/resolved/<run>/<branch>`, and nothing else reached
  those commits. `<run>` now adds eight hex digits of the run's start to the
  directory name. The printed restore command also quotes the branch and the
  ref, so a branch name holding shell characters reaches git intact.

- **`ccx vcs ship --parent` names a rebase in progress before it replays the
  branch.** A move onto a new parent, by re-parenting a tracked branch or
  adopting an untracked one, replays the branch's own commits. From a working
  copy where `REBASE_HEAD` resolves, a conflicting replay was reported as "own
  commits do not replay onto <parent> cleanly", pointing at the wrong cause.
  Ship now checks `REBASE_HEAD` before computing the move, and refuses with "a
  rebase is in progress in <dir>: finish it with ccx vcs stack continue or drop
  it with git rebase --abort, then ship again". `ccx vcs ship --dry-run`
  reports the same refusal.

- **`ccx vcs stack abort` keeps the commits of every conflict you already
  resolved.** On Oct 20 a lane resolved several stops of a stack rebase, hit
  one more, and aborted, and the abort dropped the run's pins with the
  resolved heads, so the hand resolutions were gone. Abort now writes each
  resolved branch's head to `refs/ccx/resolved/<run>/<branch>` before it drops
  the run, and prints one line per branch naming the ref and the restore
  command, `git branch -f <branch> refs/ccx/resolved/<run>/<branch>`. `<run>`
  is the name of the run's state directory, its first branch with each slash
  turned into a dash, plus eight hex digits of the run's start.

- **`ccx vcs stack submit` refuses a branch that conflicts with trunk under a
  parent another worktree holds.** On Oct 22 the merge queue ejected monorepo
  #42038 for conflicts with `dev`, and both `stack submit` and
  `stack submit --restack` still kept it on its old base and reported it
  `mergeable`. Its parent was checked out in another worktree, so the run kept
  the parent at its published head on an older `dev`, and GitHub graded the
  child only against that parent. The run now merges each branch it publishes
  above such a kept parent against the fetched trunk. When one conflicts, it
  refuses before anything is pushed, naming the branch, the conflicting files,
  and the `--include <parent>` flag that replays the parent onto trunk with it.
  `stack rebase` refuses the same way. `ccx vcs ship` is unchanged.

- **`ccx vcs ship` reports `hooks failed` when prek fails and fixes nothing.**
  A nonzero prek pass always reported `hooks fixed`, including on Oct 20 when
  golangci-lint's typecheck failed in a fresh worktree and changed no file.
  Ship now compares the files it handed prek before and after the pass. A pass
  that changed none of them reports `hooks failed`, and one that changed any
  still reports `hooks fixed`. Either way the output is surfaced and the commit
  proceeds for CI to grade.

- **Fresh cc-context worktrees pass the golangci-lint commit hook.** The
  `go:embed`'d WASM engines and grammars are gitignored build outputs, so a
  new worktree had none and the hook failed with `pattern embedcore.wasm: no
  matching files found`. A new `ensure-wasm` hook runs before golangci-lint
  and restores any missing artifact from a cache under
  `~/.cache/cc-context/wasm/`, keyed on the hash of the build scripts and the
  Rust and grammar sources. On a miss it builds them once with the existing
  `scripts/build-*.sh`, and later worktrees on the same sources reuse the cache.

- **An unscoped `ccx vcs ship` no longer sweeps untracked machine-local
  files into the commit.** On Oct 20 a lane in Forge-AI/interview-tools
  shipped with nothing staged, and the sweep committed the untracked
  `mise.local.toml` (`swept 1 path(s): mise.local.toml`), so the lane had to
  drop the commit by hand. The sweep now leaves untracked files named
  `*.local.*` or `.env*` in the working copy and reports them as `held N
  machine-local path(s): …`. Tracked files matching those names are still
  swept, and naming a path on the command line ships it as before.

- **`ccx vcs gh` runs a `gh api` read outside the installation on the user's
  token.** The guard pack rewrote `gh api /orgs/Forge-FDE/installations` to
  `ccx vcs gh`, which sent it on the checkout's installation token, and GitHub
  answered HTTP 403. Only `/user` went to the user's token. Now every
  `gh api` endpoint other than `repos/…` and `rate_limit` runs on the
  user's token, as plain `gh` would, and repository reads and the
  installation's quota stay on the app's token.

- **A ccx fetch into a partial clone with submodules no longer dies on `bad
  object 0000…`.** On Oct 20 a `ccx vcs ship --tip-only --amend` in the
  monorepo refused with `stack rebase: git fetch origin: git: exit status 128:
  fatal: bad object 0000000000000000000000000000000000000000`. The monorepo is
  a `blob:none` clone with a submodule, so git's on-demand submodule
  recursion walked every ref tip after the fetch. Git reads a ref deleted
  mid-walk, or any broken ref, as the null OID, and the walk died on it. Every
  git ccx spawns now runs with `fetch.recurseSubmodules=false`, beside the
  `fetch.writeCommitGraph=false` it already set.

- **`ccx vcs stack continue` keeps a run's `--parent` re-parenting when it
  replans.** In the monorepo drive on Oct 20, a `stack rebase --parent
  durable-step-6b-run-migration=durable-step-6a-fork-wiring --to
  durable-step-6b-infra` stopped on conflicts eight times. After the last
  `continue`, the replan for a branch that moved or landed during the stop
  refused with `--to durable-step-6b-infra cannot stop there:
  durable-step-6a-detach-route, durable-step-6a-fork-wiring, above it`. The
  replan rebuilt the plan from gt's recorded parents and dropped the
  `--parent` override, so the two branches that now sit below the moved
  sub-stack read as stacked above the `--to` tip. A run now records the
  branches it re-parents, and its replan keeps each on the parent the run gave
  it.

- **`ccx vcs ship --no-push` commits a published branch on its own head when
  its parent moved.** In the monorepo drive on Oct 20, a `--no-push` ship from
  `durable-step-6b-mac`, whose parent had moved locally, replayed the branch
  onto that parent after the commit. The commit landed off the head the lane
  had published, and the only report line was `restacked 1 branch`. The
  in-place replay now holds the shipped branch when it is published, the way
  it already held published branches below it. The report names it with a
  segment such as `kept feature on its published base though base moved — run
  ccx vcs stack rebase to replay it onto base`. A pushing ship still restacks
  and submits as before.

- **`ccx vcs stack rebase` pushes only the invoking lane's branches.** In the
  monorepo drive on Oct 19, a rebase run from step 7's top worktree planned to
  push `durable-step-6b-run-migration`, a step 6 branch no working copy held,
  because only the branches another working copy held counted as another
  lane's. Every branch below the nearest one another working copy holds now
  belongs to that working copy's lane, and the run keeps it at its published
  head. In a pushing run, a branch above the checked-out one that another
  lane's working copy holds, and everything stacked on it, is left where it
  is. Each skipped branch gets a line such as `low sits under mid, held by
  <worktree>, not pushed; its lane runs ccx vcs stack submit`. `--include`
  still takes a branch in, `ccx vcs stack continue` keeps the run's pins, and
  `ccx vcs stack submit` is unchanged.

- **`ccx vcs ship` claims each pull request it opens or updates as
  `owner/repo#N`.** It passed `cci claim --pr` a bare number, so a drive's
  `opened` records could not say which repository a pull request belongs to:
  the monorepo drive held `opened #397` and `opened #428` from captain-hook
  and cc-context beside its own `#40339`, and the landing runner could not
  tell them apart. A reader that filters `--pr owner/repo#N` finds these
  records and the older bare ones once cci matches both (cc-inbox #102); a
  reader that still filters by the bare number misses the new ones.

- **`ccx vcs ship` and `ccx vcs stack rebase` name a git rebase left in
  progress in the working copy before doing anything else.** A predecessor
  lane's stopped rebase left a monorepo worktree on a detached HEAD with a
  half-applied index (Oct 19), and ship misread it as downstack trouble,
  refusing with "own commits do not replay onto mem-d5-canary-impact
  cleanly" and later failing in `git switch`. Both commands now refuse up
  front, naming the branch being rebased, its base, and the working copy,
  and point at `git rebase --continue`, `--abort`, or `--quit`. A stack
  rebase's own conflict workspace is exempt.

- **`ccx vcs ship --tip-only` no longer reads the Graphite base of an
  ancestor it keeps at its published head.** The run looked up the base
  Graphite records for every branch of the stack, so a stale local ref of
  an untracked branch two levels down refused a tip-only ship (`mem-d7a-claim-edit
  ... is at 367e966583de here and 1fdafcad4570 on the remote, and gt does
  not track it`). Only the branches a tip-only run moves have their recorded
  bases fetched now.

- **`ccx vcs stack rebase` no longer refuses when another lane moves a
  branch the run never stands on, and names the branch when it does.** The
  ref write verified every unmoved branch of the stack, so a lane resetting a
  kept branch far below the one branch the run moved failed the whole write
  with git's raw `cannot lock ref ... is at X but expected Y` (monorepo,
  Oct 19: `mem-da4-closed-loop-replay` reset in a sibling worktree during a
  rebase that only moved `mem-da1-batch-loop`). The write now verifies only
  each unmoved branch a moved one was replayed onto, and a refusal names
  every branch that moved, from and to which head, and the working copy
  holding it.

- **`ccx vcs ship` with path arguments stages a tracked file inside an
  ignored directory.** Ship handed its paths to one `git add -A`, which
  refuses a directory an ignore rule matches even when the files under it
  are tracked. On macOS, `core.ignorecase` makes monorepo's `VERSION` rule
  match `go/sand/internal/version/`, so shipping that directory failed whole
  (monorepo #39628). Ship now stages tracked content with `git add -u` and
  each untracked file git does not ignore by name. A path holding only
  ignored files is refused with the rule that ignores it.

- **`ccx vcs ship` with path arguments commits a staged symlink under its
  own name.** A path argument that is itself a symlink resolved to its
  target before the commit was scoped, so the commit took the regular file
  and left the symlink staged. Only the directories above the last path
  element are resolved now.

- **A check run cancelled for a newer run of the same check no longer reads
  red.** `ccx vcs pr status`, `pr watch`, `vcs status`, and the ship gate
  treated every run on the head as a verdict. GitHub lists runs in no time
  order, and its own rollup state counts a cancelled run that a later run
  replaced. On monorepo, where a workflow cancels its superseded run, green
  pull requests read `ci red: grade` or `ci red: rollup failure` (#38537,
  #38482). Now the latest run of each check name decides, by start time and
  then run id, and a skipped run does not replace one that was graded. When
  the rollup lists every context, its state is regraded from the runs that
  stand. A cancelled run with no later run still reads red.

- **`ccx vcs ship --tip-only` ships onto a parent another lane rewrote
  locally.** When a sibling worktree held the parent and had amended it past
  its published head, the stack gate read that local head and refused with
  `rewrote that head ... pass --include`, though a tip-only ship publishes onto
  the parent's published head and never moves the parent. On monorepo this
  refused a child already based on the published parent (#38523). A tip-only
  run now skips the rewrite check. A child that carries the parent's
  unpublished commits is still refused.

- **The repository lookup stays off GraphQL for private repositories.** Ship,
  stack, and `vcs info` read a repository's owner, visibility, and the viewer's
  role through `gh repo view` and the viewer through `gh api graphql`, so an
  exhausted GraphQL quota failed every ship with `github metadata unavailable`
  even while the REST quota had thousands of requests left. The lookup now
  reads `gh api repos/{owner}/{repo}` and `gh api user`, and asks GraphQL about
  organization membership only for a public repository the viewer cannot
  administer, the one case where membership decides ownership. `vcs info`
  names the viewer without an affiliation when it never asked.

- **`ccx vcs ship --no-push` leaves published parents where they are.** The
  in-place restack after a commit-only ship rewrote every downstack branch gt
  read as off its parent. From a new stacked branch on monorepo that was 12
  published branches, and it rewrote their parent revisions in
  `.graphite_metadata`; the lane restored the refs by hand (cci #76726). A
  parent with a remote-tracking branch is now held and named as left off its
  parent, and `--dry-run` says the same. Unpublished parents and the shipped
  branch restack as before, and a pushing ship is unchanged.

- **`--drop-commits` publishes a head that sits behind its published head.**
  A branch whose top commits were reset away has a local head that is an
  ancestor of the head it published. The stack run took the published head
  there whatever `--drop-commits` said, so `ccx vcs stack submit
  --drop-commits` printed `taking the remote head` and the branch could never
  drop its top commits; the lane on monorepo #36888 reverted them instead
  (cci #76726). With the flag the local head is now the one published.

- **A pull request poll reads only what was asked for since the last one.**
  Every `ccx vcs pr status`, `pr state`, and `pr watch` poll used to read
  every pull request leased on the machine in the last 15 minutes. On the
  monorepo that was 333 leases and about nine GraphQL requests per poll. It
  drained the GitHub App's GraphQL quota, and every reader then sat out a
  backoff of up to ten minutes (cci #69611). A poll now reads the pull
  requests and lane prefixes its caller named, plus those another process
  asked for since the previous poll that are not already fresh. A leased pull
  request nobody asks about again keeps its last record until someone does.

- **`ccx vcs stack submit` waits out Graphite's own restack.** When a parent
  lands, Graphite's merge queue restacks the pull requests above it and
  force-pushes each one. A submit run in that window pushed the same branches,
  and the two writers interleaved. On monorepo #38083 the run reported its own
  head while origin ended on Graphite's later copy, whose diff carried both
  parents' commits (cci #75243). A run that submits anything now refuses before
  it pushes when Graphite reports a pull request of the stack `REBASING`,
  and `ccx vcs stack continue` checks again before it publishes. Graphite moved that pull
  request straight to trunk, so the existing parked-branch check missed it.

- **`ccx vcs stack submit` keeps a parent this clone has no branch for.** Another
  clone can insert a branch below one of the stack's, basing its pull request
  on a branch this clone never fetched. The submit then replayed it onto the
  parent gt last recorded here and retargeted its pull request there.
  On monorepo #37115 that dropped its Graphite parent #38074, and the lane
  repaired it by hand with `stack rebase --parent` (cci #74355). The run now
  fetches that base, tracks it onto its own pull request's base, keeps it at
  its published head, and names it on stderr. It does so when the remote
  carries the base, its pull request is open, and the branch's published head
  sits on it. When the branch's published head does not hold the base, or the
  base's own parent is missing here too, the run refuses and names them.

- **A `--pr-body-file` can replace or retract a carried release trailer.**
  `ccx vcs ship` and `ccx vcs stack submit` carried every `Release-*` trailer
  closing a live pull request body onto the new body, so a lane that reversed
  a `Release-Order` ended up with both directions in the body. Nothing in ccx
  could remove the stale line, and on monorepo #37980 the lane patched the
  body over the REST API by hand. A body file whose closing trailers name a
  key now replaces every carried line of that key. A closing trailer of the
  form `Release-Order: -` retracts the key, and both the marker and the live
  lines of that key drop out of the body. Keys the body file does not name still carry,
  and `Readers-First` now carries like a `Release-*` trailer.

- **The pull-request REST fallback reads as the user when the app's quota is
  spent.** On Oct 15 `ccx vcs pr status` refused with `403 API rate limit
  exceeded for installation ID 140742353` while the gh user's token still had
  budget, because the REST fallback reused the exhausted GitHub App
  installation token. A REST read the installation's quota refuses now retries
  once with the user's token when that token has more than 100 REST requests
  left. Otherwise, the refusal names the spent installation quota and the
  user's remaining requests, each with its reset time.

- **`ccx vcs worktree rm --wait` and `ccx vcs cleanup wait` fail at once on a
  paused deletion queue.** On Oct 15 a `worktree rm --wait` sat 13 minutes on
  a job left `pending` by another session's `ccx vcs cleanup pause`, with
  nothing saying why. Both now fail on the first poll that finds the queue
  paused, with one line naming `ccx vcs cleanup resume`, and a removal queued
  during a pause reads `queue paused until ccx vcs cleanup resume`.

- **`ccx vcs pr status` reads the queue as `unknown` when Graphite does not
  answer.** The poll used to leave the pull request without a Graphite record,
  and `pr status` then failed the whole call with "graphite has no record" even
  though GitHub's answer was fresh. The line now reads `unknown` and its verdict
  adds `queue-unknown`, so the pull request is never `landable`, while a pull
  request GitHub itself shows merged still reads `landed`. A pull request
  Graphite answered for but does not know still fails as before. `pr state`
  records carry `queueUnknown` for the same case.

- **`stack rebase --linearize` and `stack continue` retarget a pull request
  that moves below its base themselves.** When a reorder puts a branch below
  the base its pull request targets, the push would leave that base holding
  the pull request's head, which GitHub reads as merged. The publication
  used to refuse and print `gh pr edit <n> --base <trunk>` for a person to
  run, as on monorepo #37145. It now moves each such pull request onto trunk
  before the push, through the Graphite submit that records the stack, and
  names the move on stderr. The submit after the push gives every pull request
  its real base. When Graphite refuses the entry, a GitHub base edit moves the
  pull request onto trunk instead.

- **`ccx vcs worktree rm` no longer refuses a tree over tool droppings.**
  Untracked watchman cookie files at the tree's root and a pr-watcher state
  directory `.git-pr-watch/` no longer count as uncommitted changes. A clean,
  pushed worktree that watchman or a PR watch touched is now queued for
  removal instead of refused as dirty. A tracked or staged file with either
  name still counts.

- **`ccx vcs pr status` and `ccx vcs pr state` answer through REST when
  GitHub's GraphQL API fails.** On Oct 15, GraphQL answered 502 and 504 for
  about 30 minutes. Both commands hung for over four minutes on every pull
  request and then failed, while the REST pull endpoint answered in a second.
  Each GraphQL chunk now has 20 seconds, Graphite's reads have 10, and a whole
  poll has 30. When a poll fails, or a reader finds the last poll failed, the
  reader fetches each pull request it asked for from REST: the pull request,
  its reviews, the head's check runs and statuses, and the merge activity
  comment. Queue state still comes from Graphite. Those records carry
  `"source": "REST"`, and `pr status` ends their lines with `· via REST`.
  A read that no poll answers within 30 seconds also goes to REST. Before,
  it could wait out another process's poll and then run one of its own. REST
  names an app reviewer `forge-pr-reviewer[bot]`. The fallback drops the
  `[bot]` suffix, so it names reviewers the same way GraphQL does.

- **The cleanup daemon no longer copies and sorts its whole queue on every
  scheduling pass.** Picking the next job, the next physical deletion, and the
  next wake each cloned every job and sorted the copies by sequence. With 1,755
  jobs on record and a deletion slice every 100 ms, that was up to about 50 full
  copies and sorts a second. The daemon now keeps the jobs in sequence order as
  they are added and pruned, scans them in place, and copies only the job it
  hands on. Which job runs next is unchanged.

- **`@me` under `ccx vcs gh` names the gh user, not the GitHub App.** On the
  app's installation token GitHub resolves `@me` and `/user` to the app
  itself. `gh pr list --author @me` listed the app's own pull requests and
  none of the user's, and `gh api user` failed with HTTP 403
  "Resource not accessible by integration". The guard pack routes both reads
  through `ccx vcs gh`, so every agent that filtered by `@me` silently missed
  its own pull requests. An `@me` qualifier or flag value now becomes the
  login `gh config get user` names before gh runs, so the read stays on the
  app's quota. `gh api user` and `user/…` endpoints run on the user's token.

- **`ccx vcs worktree rm` no longer refuses a clean tree because a macOS
  daemon holds a file it cannot place.** The idle check skipped such a
  descriptor only for ten listed Apple services. intelligenceflowd was not one
  of them, so every removal refused with `could not verify that <tree> is
  idle`. The check now skips such a descriptor when another user started its
  process. It also skips one held by a system daemon. That is a valid platform
  binary under `/System/Library/` or `/usr/libexec/` on the sealed system
  volume, started by launchd and without a terminal. The receipt names each
  one as `ignored: <process> (pid <n>, <reason>)`. A shell, editor, agent, or
  build still refuses, and so does a daemon's descriptor that the check can
  place in the tree.

- **A redirected `gh` read keeps one redirection when it is routed through
  `ccx vcs gh`.** The capt-hook guard pack rewrote `gh pr view 12 > /dev/stdout`
  to a command carrying the redirection twice. It built the replacement from the
  command's whole source text, which includes its redirections, and the splice
  that swaps the replacement in keeps them too. Under zsh, two `> /dev/stdout`
  on one command feed its output back to itself without end, and a reader
  waiting for end of input grows until the host runs out of memory. The
  replacement is now built from the command's words alone.

- **A ship in a partial clone no longer stops half way through moving the
  worktree.** After publishing, ship moves the worktree onto the published
  head with `git read-tree -u`. In a `blob:none` clone such as the monorepo's,
  that checkout fetches missing blobs from the promisor remote. With
  `fetch.writeCommitGraph` set, the fetch also rewrites the commit-graph, so
  it failed with `could not fetch <oid> from promisor remote` while another
  worktree held `commit-graph-chain.lock`. read-tree had already deleted
  files, which left monorepo #36513's worktree half checked out. Every process
  ccx starts now runs with `fetch.writeCommitGraph=false`, so an explicit or
  lazy fetch never takes that lock.

- **Resuming an interrupted worktree move no longer refuses its own files.**
  `stack continue`, or a ship rerun, refused the files a stopped move left
  behind as uncommitted work. It now puts them back and moves the worktree
  again, when every changed path is one the move changes and either holds the
  published head's content or is missing. Any other change still refuses.

- **`ccx vcs stack submit --include` takes a branch another worktree holds
  even after origin rewrote it.** A held branch whose local head is an older
  published head was kept at its published head whether `--include`
  named it. The refusal then asked for the same `--include` flags the run was
  given. An included branch is now read at its published head and moves with
  the run. Its receipt is updated against the one the plan read, even when the
  plan set that receipt aside.

- **A landed parent no longer blocks `--to`.** When a branch was last
  published onto a parent that has since landed, the run brought the parent
  back to drop it, and `--to` refused it as a branch above the stop. The check
  now skips a parent whose pull request landed or that `--landed` names.

- **A `head` or `tail` after `ccx code grep` no longer hides counted
  matches.** The grep header counts every match, so `ccx code grep X . |
  head` printed "6 matches in 6 files" over three file sections, with no
  overflow footer to say the rest were cut. The capt-hook pack now replaces
  that sink with `cat`, in a compound line too, and the note says to raise
  `--budget` or narrow the path. Another stage between the grep and the sink,
  a sink reading its own file or a redirect, a grep nested inside another
  command's substitution, and `# ccx:raw` still run as written.

- **A stalled deletion slice throttles the slice after it.** The governor
  noticed a slice of 100ms or more only at its next 5s sample, and the rest
  after that slice was paced at the full rate. A slice that long has already
  spent its whole 100ms share, so the next one started at once, and a
  stalling volume took back-to-back slices for up to 5s. The stall hold now
  engages as the slice ends: its rest is paced at the floor of 100 entries a
  second, and `cleanup status` reads `slices stalled past twice their time
  budget` from then on. Lifting the hold still takes three samples with no
  stalled slice.

- **The cleanup daemon's governor paces every deletion.** Three paths ran
  past it. A job a wait command polled deleted unpaced and past the throttle
  for as long as the polls kept coming. A slice that spent its 50ms on
  directories and removed little rested only for what it removed, so the next
  one followed at once. A sampler that could not read `fseventsd` ran the full
  1,000 entries a second. An awaited job now keeps its place ahead of the
  queue and deletes at the governed rate. A slice rests for the larger share
  it used of its 100 entries or its 50ms. An unreadable sampler holds the
  floor of 100 entries a second. The governor also drops to that floor when a
  slice takes 100ms or more, which takes one operation stalling for a whole
  50ms, and returns after three samples with no stalled slice. `cleanup
  status` then reads `throttled at N% cpu: slices stalled past twice their
  time budget`. A wait on an idle queue now starts after the governor's first
  5s sample.

- **`ccx vcs ship --tip-only` replays the tip onto a rewritten parent's
  published head.** When another lane amended or restacked the parent, the
  tip-only ship refused and named `ccx vcs stack submit`. From the child's
  worktree that verb dead-ends too: `stack rebase` refuses the parent's
  diverged local ref, and a submit would move a parent another lane owns or
  the merge queue holds. Lanes fell back to a raw `git rebase --onto`. The
  ship now replays only the tip's own commits onto the parent's published
  head and pushes only the tip. A parent that only advanced still leaves the
  tip on its base.

- **`ccx vcs stack rebase` and `stack submit` replay a child off its
  parent's pre-rewrite copy.** When another working copy rewrote and
  force-pushed a parent, a child cut from the old head still carries that old
  copy. The stale local parent branch in that working copy holds it too.
  `stack rebase` counted the copy as parent work origin lacks and refused with
  `carries 1 commit(s) of <parent> that origin does not`. `stack submit`
  refused with `<parent> has diverged from origin/<parent>`. A commit that any
  former head in the parent's remote-tracking reflog reaches was published.
  Both verbs now take a parent another working copy holds at such a head at
  its published head, and the child replays onto it without the old copy. So
  does a run that pushes nothing, as `stack rebase` does when no branch has an
  open pull request.
  Parent commits origin never held still refuse, as does a rewrite of a branch
  this working copy holds.

- **`ccx vcs gh` runs outside a checkout.** It looked up the current
  checkout's repository even when the command named none. A read run outside
  a git repository, such as a job log fetch from a scratch directory, failed
  with `not a git repository` before gh started. A `gh api` endpoint
  under `repos/OWNER/REPO` now names its repository the way `--repo` does, so
  the read draws on that repository's installation. With no repository to
  name, gh runs on the user's token as it would alone and reports its own
  error when the command needs one.

- **A restated pull request body keeps the release bot's `Release-*`
  trailers.** The release bot writes lines such as `Release-With: dashboard
  api` and `Release-Order: api before dashboard` at the end of a pull request's
  body. A later `--pr-body-file` from `ccx vcs ship` or `ccx vcs stack submit`
  replaced the body wholesale, so the squash on monorepo #34980 landed without
  them. Before it overwrites the body of an open pull request, ccx now reads
  the live body and appends each `Release-*` trailer from its closing trailer
  paragraphs that the new body lacks, matched line for line. A new body that
  already carries them is sent unchanged.

- **The retry a refused pull request restate prints keeps the `Release-*`
  trailers.** When GitHub refused the body write, the `finish it with:` hint
  named the raw `--pr-body-file`, so running that `gh` command by hand dropped
  the trailers ccx had carried forward. The carried body now goes to a temp
  file that outlives a refused write, and the hint's REST and GraphQL commands
  both name it, for every pull request left to restate. A body piped on stdin
  that needed the trailers is named the same way instead of as `-`.

- **`ccx vcs stack rebase` accepts the `--include` its refusal names.** A
  rebase keeps another lane's branch that this lane sits on at its published
  head, and refuses when that head no longer serves the branches above it,
  telling you to pass `--include <branch>`. Only `stack submit` took the flag,
  so the rebase failed with `unknown flag: --include`. The rebase now takes
  `--include <branch>`, repeatable, and moves and publishes that branch with
  the rest of the run.

- **`ccx vcs stack rebase --parent` and `--linearize` no longer stall in a
  repository with thousands of branches.** For every branch a run names a
  parent for, the rebase asked git once per tracked branch whether that
  branch's head sat below it. On the monorepo's 3,100 tracked branches that
  was 3,100 `git merge-base --is-ancestor` calls per named branch, and a
  dry run ran past four minutes. The rebase now lists the named branch's own
  commits once and checks only the heads among them.

- **`ccx vcs stack submit` stops republishing pull requests that sit on
  another lane's branch with no pull request.** A submit keeps a branch
  another working copy holds at its published head and opens no pull request
  for it, so Graphite tracks no stack for the pull requests above it. The
  submit then republished those with fresh heads on every run, which cannot
  help. It now names each such branch and the `--include` flags that open
  their pull requests with the stack, and republishes nothing.

- **A `ccx vcs stack rebase` with no pull request to push no longer refuses
  over published heads it never pushes.** A run whose branches have no pull
  request rebases locally, but it planned as a pushing run first. A branch an
  earlier local-only `--linearize` moved stayed at its stale published head in
  that plan, and the plan refused it as carrying no head of its new parent.
  The run now settles on local-only before it reads published heads. A run
  that does push names the stale published head and how to move it.

- **`ccx vcs ship` refuses a staged index that leaves a tracked edit out.**
  With no paths, ship commits exactly the index once anything is staged, so a
  `git rm` or `git mv` beside unstaged edits to other files committed only the
  deletions, as on cc-context #364 and cc-skills #383. Ship now refuses before
  anything moves when a tracked file holds changes none of which are staged,
  naming it; `--dry-run` reports the same refusal. The unstaged half of a
  partially staged file still stays behind.

- **`ccx vcs ship` refuses a value word as a branch name.** Git accepts a
  branch named `false`, so `--new-branch=false` cut, tracked, and submitted
  one, as on monorepo #34975. `--new-branch`, `--branch`, and their aliases
  now refuse `true`, `false`, `null`, and `none` in any case before any
  repository read, naming the flag and the value.

- **`ccx vcs ship` drops the Graphite decline from its report when nothing
  fell back.** A repository with a stale `.graphite_repo_config` that Graphite
  has no access to printed `lane git (graphite cannot submit to …)` on every
  ship, restack, and stack rebase, as did one opted out with `ccx.nogt`. Those
  two lead with no lane segment now; `ccx vcs info` still names the verdict.
  Every other decline keeps its segment.

- **A bare push to an open pull request claims it in cci.** Outside the
  Graphite lane, a ship without a PR flag skipped the pull request step, so
  it claimed nothing. In a session with `cci` on the PATH it now looks up the
  branch's open pull request and claims it with `--rel updated`. `--no-pr`
  skips the lookup.

- **A session without the ccx MCP tools is no longer told to load them.** The
  guard pack told every fresh session to load the deferred ccx tools with one
  `ToolSearch` call. A `SessionStart` hook's input names no MCP server, so the
  hook could not tell whether the session had them, and a remote worker
  started with `--strict-mcp-config` and no cc-context server ran the search
  and matched nothing. The guidance now travels in the MCP server's own
  instructions, which a client receives only from a server it connected, and
  the `SessionStart` nudge is gone. A session holding the `ccx` CLI alone
  hears only the guard pack's CLI directions.

- **`ccx vcs stack submit` republishes over Graphite's restack of a parked
  pull request.** On monorepo #34213, after its parent landed, Graphite
  restacked `monitor-titles-api-slug` onto a newer `dev` and deleted
  `graphite-base/34213` between the submit's leases and its push, and the
  atomic push refused both refs as stale though the patches were identical.
  The stale-lease recovery compared patches from the submit's own trunk pin,
  so a restack onto a newer trunk never matched, and it never re-read the
  graphite-base lease. It now compares only each branch's own commits,
  whatever base they sit on, and re-leases each parked graphite-base branch,
  dropping its move when Graphite already deleted it; `ccx vcs ship` re-leases
  it the same way.

- **`ccx vcs ship` leaves the branches above it that other working copies
  hold.** On monorepo, each branch of the oncall stack lived in the worktree
  of the lane editing it, and a plain ship from `oncall-card-manage` replayed
  `oncall-deploy-discovery` onto `oncall-escalation-reason` under the lanes
  holding them; only `--tip-only` shipped. Ship moved and resubmitted every
  published branch above the shipped one, wherever it was checked out. A
  branch above it that another working copy holds now stays where it is, with
  the branches above it, both locally and on the remote, and the report names
  it in a `left <branch> (checked out in <path>)` segment. `--all-lanes`
  carries it as before, and `--dry-run` lists it as left instead of moved.

- **`ccx vcs stack drop` finishes in seconds and replays branches other
  working copies hold.** On monorepo, with 2,742 branches tracked, each drop
  ran about 20 minutes: it checked every tracked branch for the dropped commits
  with its own `git merge-base` process, twice. It now asks git once with
  `for-each-ref --contains`. The replay also held every branch above the
  dropped one that another lane had checked out, so the strand check found
  them still carrying the dropped commits and refused, as on fix-go-3's
  `drop-go-catalog`. Those branches now move and their working copies follow;
  a copy with uncommitted work refuses the drop before any pull request is
  retargeted.

- **`ccx vcs stack submit` waits on Graphite for a stack record that still
  holds a landed pull request instead of naming `pr recreate`.** Graphite drops
  a landed pull request from the record by itself, approvals intact: on monorepo
  #33116 within about three hours of the landing, and on #33129 about 93
  minutes after #33122 landed. Submit, rebase, and continue now print a
  `waiting on Graphite` line naming the landed pull requests and exit 0, so no
  lane recreates approved pull requests for a record that clears on its own.
  A record holding a pull request that closed without landing still refuses
  and names `ccx vcs pr recreate`.

- **A submit moves a pull request Graphite parked and stopped restacking.**
  After a parent landed, the merge queue parked monorepo #33251 on
  `graphite-base/33251` and never restacked it. An hour later
  `ccx vcs stack continue` resolved every conflict and then refused to publish,
  telling the caller to wait for a restack that was not coming, and the lane
  moved refs by hand. The refusal now holds only while Graphite reads the
  parked pull request as `REBASING` or queued; otherwise the submit moves it
  onto its new base. A refusal inside a stack run names
  `ccx vcs stack continue`, which publishes the saved run.

- **`ccx vcs stack continue` refuses a staged file that still carries
  conflict markers.** Continue checked only for unmerged index entries, so a
  file staged with `git add` while its `<<<<<<<`, `=======`, and `>>>>>>>`
  lines were still in it passed as resolved, and the run published the
  markers, as in `admin.rs` on monorepo #33648. Continue now reads the staged
  resolution as a text diff against `HEAD` and refuses while it adds any
  marker line, naming each one as `path:line`. The diff is forced to text so a
  `-diff` file such as `yarn.lock`, which `git diff --check` skips, is read
  too. The check covers both a ccx stack
  rebase's conflict workspace and a stranded rebase ccx did not start.

- **A ship never leaves a checkout behind the branch it moved.** After
  publishing, ship moves each source branch onto its published head and then
  moves the working copy holding it. When that working copy could not
  follow, the branch had already moved, so its index and files stayed on the
  older trunk and `git status` showed every trunk change in between as a
  staged reversal, 88 files of it on monorepo #33579. Ship now moves the branch and
  its receipt back onto the source when the working copy cannot follow, and
  names the cause; `ccx vcs stack continue` moves them again.

- **Stack submit refuses a branch reset behind its own published amend.** A
  `ship --amend --tip-only` published an amended head, and another agent then
  ran `git reset --hard` in the same working copy, putting the branch back on
  the head it held before the amend. A `stack submit` from a child lane
  replayed that older head onto trunk and force-pushed it, dropping the
  published amend without a word, as on monorepo #33534. The dropped-commit
  check matches commits by subject, so an amend that keeps its subject passed.
  When the branch's reflog shows the local head is one it held before the
  published head, stack submit now refuses the branch and names the reset.
  `--drop-commits` still publishes the local head.

- **A ship finishes a dead publication run its branch has moved past.** A
  ship killed after its push left a publication run behind. The next ship
  on that branch committed first, then finished the dead run and refused
  with `cannot lock ref ... is at <new commit> but expected <old source>`.
  Recovery took `ccx vcs stack abort`, a reset, and a cherry-pick, as on
  monorepo #33287. Once the push is out, publication no longer re-verifies
  the source refs. A branch that moved keeps its local head and is named.
  The ship then publishes the new commit.

- **A pull request read no longer waits forever for a poll it can use.** Each
  record a shared poll writes carries the poll's start time, and a read wanted
  records polled less than 30 seconds before the current time. On monorepo a
  poll over about 300 leased pull requests takes 60 to 250 seconds, so its
  records were already stale when they landed. Only the process that claimed
  the next poll got an answer, and `ccx vcs pr status` ran for 5 to 12 minutes
  while about ten `pr watch` processes won the claims. A read now accepts
  records polled up to 30 seconds before the read began, so the poll in flight
  when it started answers it however long that poll takes.

- **No stack submit opens a pull request without a prepared body.** A fresh
  `ccx vcs stack submit` opened a pull request for every branch that had none,
  titled and described from its commit, and opened monorepo #33429 with no
  body. Only a resumed run held such a branch back. Stack submit, continue,
  and a ship's downstack now push a branch with no pull request and no
  `--pr-title` and `--pr-body-file` for it without submitting it, `--new-pr`
  included, and name the `ccx vcs ship` command that opens it. Ship's own tip
  still opens its pull request.

- **No `ccx vcs` command waits behind another's pull request poll.** The
  shared pull request cache held one repo-wide lock across every GitHub and
  Graphite request a poll made. On monorepo about twenty `pr watch`,
  `pr status`, `pr state`, and `ship` processes queued on it, and a ship sat
  ten minutes after its push to record the pushed heads. A read of fresh
  records now takes no lock, and a read renews its leases by touching one file
  per pull request or lane. The lock covers only the load, merge, and save of
  the cache file. A poller claims the shared poll by writing its attempt time.
  A concurrent reader waits out the interval for that poll's result, never for
  a lock. The result merges onto whatever landed while the poll ran, a
  recorded push included.

- **The graphite lane opens a pull request with the prepared body.** A ship
  or stack submit that opened a pull request created it with the commit
  message as its body and wrote the `--pr-body-file` body in a restate after
  the submit. Review bots graded the commit message first, and a ship that
  stalled after the submit left it in place for good, as on monorepo #33230.
  Each pull request the submit opens now carries the stated title and body in
  its create entry; the restate runs only for a pull request that was already
  open.

- **`ship` honours Claude Code's commit attribution setting.** Every commit
  made from a Claude session got a `Claude-Session-Id` trailer, even where
  `attribution.commit` is `""`, Claude Code's own switch for no commit
  attribution. Repositories that forbid attribution trailers had to strip it
  by hand. `ship` now reads `attribution.commit` from
  `.claude/settings.local.json`, then `.claude/settings.json` at the
  repository root, then the user's `settings.json` under `CLAUDE_CONFIG_DIR`
  or `~/.claude`, and writes no trailer when the first file that sets it sets
  it empty. A settings file that does not parse refuses the ship and names
  the file.

- **`stack submit`, `ship`, and `worktree add` adopt an untracked branch
  chain.** A stack cut in another clone reaches this one as branches Graphite
  never tracked here, often with no local branches below the tip, and submit
  refused with a `gt track` to run per branch. These verbs now walk the
  branch's first-parent ancestry down to its nearest tracked ancestor, create
  the local branch each remote-only branch lacks at its remote head, and track
  every branch onto the one below it, bottom-up. Two untracked branches at one
  commit, or one off the first-parent line, still refuse, naming every
  candidate.

- **`pr status` stops reporting CI red on a landed pull request.** The
  queue closes what it lands, and runs it cancels on the way leave the head's
  rollup at `FAILURE` with every check under it green, so a landed line read
  `ci red: rollup failure`. A landed line now carries no CI segment, and
  `--json` omits its `ci` key.

- **`stack submit` moves a pull request Graphite left parked.** A submit
  that gave a pull request its parent could leave it on Graphite's
  `graphite-base/<n>` branch, and the verdict skipped it as Graphite's to
  move, so the run reported success with the base still wrong. The verdict now
  retargets a parked pull request the run submitted onto its parent, and a
  retarget GitHub refuses fails the run after the local refs move instead of
  only printing the command.

- **`stack submit` names every held branch it needs `--include` for.** A
  refusal over branches another lane holds named one branch at a time, and
  taking that one in could strand the next, so finding the full set took a
  rerun per branch. One refusal now names every kept branch whose parent
  moved, whose published head lacks work a branch above it carries, or that
  was never pushed, with the `--include` flags that take them all in.

- **`stack submit` words its never-pushed refusal and its unmoved-base failure
  the same for one branch as for several.** The never-pushed refusal joins one
  reason per branch, as the other held-branch refusals do, and the failure after
  a refused retarget no longer reads "#9001 still sit off".

### Security

- **Go toolchain 1.26.9 and `golang.org/x/net` v0.60.0.** `govulncheck` flagged
  GO-2026-6608 through GO-2026-6617 in `crypto/tls`, `net/http`,
  `net/textproto`, and `golang.org/x/net` at the previous versions.

### Changed

- **`worktree rm` queues a removal while `ccx vcs cleanup pause` holds the
  queue.** It used to refuse with "the queue is paused". It now runs the
  main-working-copy, trunk, lock, submodule, nesting, volume, and dirty-tree
  refusals, skips the live-process and watcher checks, records a `pending`
  job, and moves nothing. `cleanup status` lists the job as `pending`, a repeat
  `rm` rejoins it, and `rm --wait` waits for the resume. On `resume` the daemon
  runs each pending job's whole preflight again in queue order. It blocks a
  job that preflight refuses or whose tree changed, and removes the rest at the
  queue's pace. Deferred workspace releases and `cleanup adopt` still refuse
  while paused. The daemon protocol moves to 5, so the next queue-changing
  command replaces a protocol-4 daemon.

- **`stack submit` stops republishing a pull request a fresh head cannot
  repair.** When a pull request's old parent landed through the merge queue,
  Graphite's stack record can keep the landed pull requests beside it after
  its newest version records the right base, and `mergeability-status` then
  holds no row for it. Each `stack submit` republished it with a fresh head,
  restarting CI, and still refused naming only the parent. The
  untracked line now names the landed or closed pull requests Graphite still
  stacks it with, `stack submit` skips the republish for it, and the refusal
  says that neither a fresh head nor a close and reopen clears the record.

- **`--linearize` and `--parent` replay only each branch's own commits.** A
  branch gt did not track, or tracked on trunk, was recorded from its merge
  base with trunk, so a branch cut from a sibling or from an older head of its
  parent was replayed from a trunk commit and carried the commits below it a
  second time. Its old base now starts past the furthest head of any branch
  below it in the new chain that it holds. When that is not its new parent's
  head, it also starts past each leading commit that copies one of theirs by
  patch or by author, date and message, which drops the stale copies a branch
  cut before its parent was amended or rebased still carries.

- **Stack rebase, submit, and ship build on a downstack head another lane
  pushed.** When another lane pushed over a branch below the one checked out
  that this lane had published, the run refused with "remote head holds
  commits this lane has never held", so lanes fell back to `--tip-only` or a
  raw rebase. A remote head that still sits on the published base and carries
  every published commit, as a fast-forward does, is now taken as that
  branch's head. The run still refuses a remote head that drops a published
  commit, and any foreign push to the branch checked out.

- **A `--no-push` stack rebase leaves a kept branch another lane has checked
  out where it is.** A branch the run keeps, such as one below a `--parent`
  or `--to` scope, moved onto its remote head when its local ref lagged, and
  the run reset, or refused over, the working copy that held it, so a
  continue stopped on another lane's checkout it never meant to touch. The
  run now leaves that ref and its working copy alone and names the branch in
  its summary.

- **Stack rebase, submit, and continue move a branch another lane has checked
  out instead of refusing it.** A moved branch held by another clean working
  copy used to stop the run with "finish or detach that checkout", so lanes
  detached their worktrees to let a restack through and were left on a
  detached HEAD afterwards. The run now moves the branch and resets that
  working copy onto its new head, still on the branch, as `ccx vcs stack
  restack` already did. Uncommitted work in the holding copy still stops the
  run before any branch moves.

- **`ccx vcs ship` runs the repository's hooks on every commit by default.**
  Ship used to skip the prek suite, and git's own hooks on the commit and the
  push, wherever the commit was bound for a pull request, leaving the check to
  CI. A formatter hook that never ran locally then failed the pull request's
  CI after the push. Ship now runs the hooks wherever the commit lands, a pull
  request's branch included. `--no-verify` and `--yolo` still skip them, and
  `--verify` now states the default.

### Added

- **`stack submit --new-pr <branch>` and `ship --new-pr <branch>` open a new
  pull request in place of a closed one.** A branch whose pull request closed
  without merging reads as abandoned, so the run dropped it and refused a
  `--pr-title` or `--pr-body-file` naming it. When the closed pull request was
  the wrong one to keep, such as a stack closed to clear a stale Graphite
  stack record, no ccx verb could open its replacement, and `gt submit`
  aborted on its cached pull request number. `--new-pr` keeps the branch in
  the run and has the Graphite submit open a fresh pull request for it. It
  refuses a branch whose pull request is open or landed, one with no pull
  request, and one `--landed` also names.
- **`ccx vcs gh -- <gh args>` runs a gh read on the GitHub App's quota.** It
  runs `gh` with `GH_TOKEN` set to the read-only installation token that
  ccx's own reads use, so polls such as `gh pr checks`, `gh pr view`, and
  `gh run watch` stop spending the gh user's GraphQL quota. The repository
  is `--repo`'s or `GH_REPO`'s when named, else the checkout's. With no app
  installed, or `GH_TOKEN` or `GITHUB_TOKEN` set, gh runs on the user's
  token. Streams pass through and ccx exits with gh's code. A command that
  fails once its token has expired, such as a long watch, runs again on a
  fresh one.
- **The guard pack routes read-only gh calls through `ccx vcs gh`.** A
  `gh pr view|checks|list|diff|status`, `gh run view|list|watch`,
  `gh issue view|list|status`, or `gh api` call that names no method and
  sends no field is rewritten to `ccx vcs gh -- …`, and a JSON-flagged one to
  `ccx format -- ccx vcs gh -- …`, once the resolved ccx carries the verb.
  Writes, `gh api graphql`, and calls inside a substitution stay as written;
  `# ccx:raw` opts out.

### Changed

- **Git `stack new` creates thin lanes by default.** With `CCX_STACK_NEW`
  unset, new Git lanes use the shallow, partial, sparse store and share
  source cc-notes records. `--full-history` and `CCX_STACK_NEW=full` retain
  explicit full-checkout choices. jj defaults remain unchanged. Binding,
  ancestry, publication, and bounded-deepening refusals still apply; a
  refusal never retries with full history.
- **A submit that keeps a clean branch on its old base says so.** `stack
  submit` and a pushing `ship` leave a published branch on its recorded trunk
  base while it still merges cleanly, so trunk fixes since that base never
  reach its pull request. The plan's per-branch `stays on` field was the only
  trace, and an 8-PR stack whose checks needed a trunk fix read the run as a
  no-op. The plan now closes with `old base kept · <branches> · lacks
  <trunk>@<pin> · --restack replays the stack onto it`.

### Fixed

- **A `ship` with neither `--draft` nor `--publish` publishes only its own
  pull request.** Every update a gt-lane ship sent carried `draft: false`, so
  a ship that resubmitted the branches above its own, or below it, published
  each held draft among them. Without either flag the update now carries the
  draft field for the shipped branch alone, and every other branch keeps its
  draft state, as under `stack submit`. `--draft` and `--publish` still
  convert every pull request the ship submits.

- **`stack submit` refuses to publish a branch without another lane's
  unpublished work it carries.** A branch another lane holds is kept at its
  published head, and the branches above it were replayed onto that head. When
  the holder had committed a fix it never pushed and the top branch was
  restacked onto it, submit published the top without the fix and moved the
  local top off it too, until a rerun with `--include`. Submit now refuses
  before anything moves, naming the kept branch and the commits at stake;
  `--include` publishes it with the run. A kept branch whose unpublished
  commits the branches above it do not carry, or that only replays its
  published commits onto newer trunk, still lets them publish.

- **`stack submit` leaves an open pull request's draft state alone.** Its
  `--draft` flag reads "open new PRs as drafts", but every Graphite update it
  sent carried `draft: false`, so each submit published a held draft at any
  depth of the stack. One draft at a stack's tip went ready for review three
  times in a day. Submit now sets the draft field only on the pull requests
  it creates, published by default and drafts under `--draft`, and omits it
  on updates. `ship` still converts an existing pull request with `--draft`
  and `--publish`.

- **A published rebase moves a held branch whose replay dropped what its new
  base already added.** After publishing, `stack rebase` keeps a branch
  another clean worktree holds at its old local head unless its published
  head carries the same patches. A replay that drops a hunk, or a whole
  commit, because the new parent already adds the same lines changes those
  patches, so a `--linearize` run left three clean worktrees behind with
  "its published head carries other changes". The branch now also moves
  when its published commits are its own, less any the replay emptied, and
  its published tree is what merging its local commits onto the new base
  makes.

- **A published rebase records every branch's new parent in gt.** The gt
  parent was rewritten only for branches whose local ref moved onto its
  published head. A branch kept at its local head kept its old gt parent
  while its pull request sat on the new one, and a `--linearize` run left
  two branches recorded on `dev`. Every branch the run publishes now gets
  its parent recorded; a kept branch reads as needing the restack it needs.

- **`stack rebase` leaves a pull request's draft state alone.** Its
  Graphite submit sent `draft: false` on every update, the same as `ship` and
  `stack submit`, so a plain `ccx vcs stack rebase` marked a held draft pull
  request ready for review. A rebase now omits the field, which Graphite
  reads as no change, and a draft stays a draft. `ship` and `stack submit`
  still publish by default, and `--draft` still opts out.

- **`ship` infers an untracked branch's parent against the remote trunk.**
  The nearest tracked ancestor was read from the branch's commits above the
  local trunk. In a worktree whose local `dev` sat 65 commits behind
  `origin/dev`, a branch with no commits of its own above `origin/dev` took a
  landed tracked branch for its parent, and `ship --dry-run` refused because
  two landed untracked branches sat between them. The candidates now come
  from the commits above the remote-tracking trunk, so that branch is
  recorded on trunk. A landed branch can no longer be the inferred parent,
  so the step that swapped one for trunk is gone.

- **A process whose arguments the kernel cannot read no longer blocks
  `ccx vcs worktree rm`.** `kern.procargs2` fails with `input/output error`
  for some live processes, such as a `python3.14` the guard met while
  removing a merged `stack-enqueue` tree. The activity guard turned that into
  a failed probe, which refused any tree that was unpushed or dirty, even
  though the process's working directories and open files were already read
  and none sat in the tree. Those now decide alone: the guard refuses only a
  process whose working directory or open file is inside the tree, or whose
  readable arguments name it.

- **`ship` refuses to drop the branch it ships when someone closed its pull
  request.** A closed, unmerged pull request marks its branch abandoned, and
  the stack rebase drops abandoned branches. That is right for a branch below
  the one being shipped. When the closed pull request was the shipped
  branch's own, a `--tip-only` ship with `--pr-title` refused with
  `named <branch>, which this run leaves out`. Without PR flags it dropped the
  branch from gt's state and then failed with `gt state has no parent`. Ship
  now refuses before anything moves. The refusal names the pull request and
  `gh pr reopen <n>`.

- **The cleanup queue drains on a machine with a busy `fseventsd`.** The
  governor paused deletion while `fseventsd` ran above half a core and resumed
  only after three samples under a quarter core. On a machine where other work
  keeps `fseventsd` above a full core, deletion never resumed: no job finished
  for more than 30 hours while 1,713 waited. The throttle now measures
  `fseventsd` against its own ambient load, learned from samples taken while
  deletion ran no faster than its floor. It slows deletion to a floor of 100
  entries a second instead of stopping it. The full rate rises from 250 to
  1,000 entries a second. In a 10s test on a loaded machine, deleting 2,000
  entries a second moved `fseventsd` by less than its sample-to-sample noise.

- **`worktree rm --wait` and `cleanup wait` no longer wait behind the whole
  deletion queue.** A wait returned only once the daemon reached its job in
  queue order. The queue had stalled at 1,713 jobs because `fseventsd` ran
  above the throttle, so waits hung for hours. Each wait poll now marks its job
  as awaited for 10s. The daemon deletes awaited jobs, in queue order, before
  any job nobody awaits, without the rate cap or the `fseventsd` throttle. A
  wait lasts about as long as its own tree takes to delete, plus any awaited
  trees queued ahead of it. The status query gains an `await`
  field, which moves the daemon protocol to 4. The next queue-changing command
  replaces a daemon on protocol 3.

- **`ccx vcs gh` refuses a write instead of sending it on the read-only
  token.** A lane copied the `ccx vcs gh -- …` prefix from the guard pack's
  rewrite note onto `gh api -X PUT …/pulls/27/merge`, and GitHub answered
  `403 Resource not accessible by integration`. The verb now runs only a
  `gh api` `GET` outside `graphql`, a `gh search`, or a command whose verb is
  `view`, `list`, `status`, `checks`, `diff`, or `watch`. Anything else fails
  before a token is minted, naming the plain `gh …` command to run on the
  user's token. The rewrite note now says the verb runs reads only.

- **`ccx vcs worktree add` tracks a newly cut branch in Graphite.** A branch it
  cut from trunk had no gt parent, so `ccx vcs ship --dry-run` refused with
  "gt state has no parent for <branch>" and lanes ran `gt track --parent dev`
  by hand. In a Graphite repository, `worktree add` now runs `gt track
  --parent` in the new working copy, naming the branch it cut from: trunk, or
  the branch checked out here when the repository has no remote.

- **`ccx vcs pr status` reads a conflicting PR as `blocked:conflict`.** It
  read #31511 as `blocked:ci-pending` while GitHub reported it conflicting.
  The shared poll's GraphQL record holds mergeability `UNKNOWN` until GitHub
  computes it, and a rate limit serves it stale. In either case the verdict
  now reads mergeability from GitHub's REST pull endpoint, asking once
  more while GitHub computes it. A PR still uncomputed reads
  `blocked:mergeable-unknown` instead of `landable`, and a `DIRTY` merge state
  counts as a conflict. `ccx vcs status` falls back to the REST endpoints for
  each branch when its GraphQL query fails, so the `blocked` line still names
  the conflict.

- **`stack new` cuts a child in the clone that holds its parent.** With
  `CCX_STACK_NEW` unset, a child of a non-trunk branch in a full checkout went
  into the thin store, which adopted the parent at its last publication. When
  the parent's own clone had moved past that publication, the child started
  without the parent's newer commits: `yasyf/test-serial-guard` was cut at
  `dbf9832` while its parent sat at `94f2494`. The default now cuts such a
  child in the calling checkout's clone from the parent's local head. `--thin`
  and `CCX_STACK_NEW=thin` still adopt the published parent into the store.

- **Concurrent fetches no longer refuse each other on the commit-graph lock.**
  A clone that sets `fetch.writeCommitGraph` makes every fetch rewrite
  `objects/info/commit-graphs/commit-graph-chain.lock`, and every worktree of
  the clone shares that one file. When two lanes ran `stack submit` at once,
  the second fetch failed with `Unable to create '.../commit-graph-chain.lock':
  File exists`. Every fetch ccx runs, through git or `jj git fetch`, now sets
  `fetch.writeCommitGraph=false` through `GIT_CONFIG_COUNT`, after any entries
  the environment already carries.

- **`worktree rm --path` removes an orphaned worktree.** A pool worktree whose
  repository was re-cloned keeps a `.git` file naming an admin dir that no
  longer exists. rm refused it as a broken checkout, and `git worktree repair`
  could not help, since the admin dir was gone. rm now moves such a tree from
  `~/.claude/worktrees/<repo>/<name>` to `~/.Trash/<name>-<timestamp>`, from
  any directory. It still refuses a tree outside the pool, a `.git` that is
  not a regular file, and a tree a live process holds. On macOS `--force`
  waives none of these.

- **`pr status` and `status` stop reading Graphite's held check as pending CI.**
  Graphite keeps `Graphite / mergeability_check` in progress on purpose while a
  pull request needs a restack or waits on its downstack. Both commands counted
  it as a running check, so a stack whose bottom needed a restack read
  `ci pending: 1 running` and `blocked:ci-pending` on every PR above it. They
  now leave that check out of CI and out of the checks a base normally grades,
  and read Graphite's mergeability status instead. `pr status` names
  `needs-restack (parent landed)`, `needs-restack`, or
  `waiting-on-downstack #N` in its verdict. `status` shows the state on the
  `merge` line, with a `blocked` line naming the fix or the pull request below.
  The mergeability request is batched in forties, because Graphite answers 413
  to fifty pull requests. `pr watch` reports green once only Graphite's check
  is outstanding.

- **`vcs auth status` answers when the user's GraphQL quota is spent.** It
  asked the spent quota for its own size over GraphQL, so it failed with
  `API rate limit already exceeded` exactly when it was needed. It now reads
  the login over REST and reports the quota from the refusal's headers as
  `0/5000 GraphQL left` with its reset time.

- **A pull request in merge-queue failure handling reads queued.** When a
  queue batch fails CI, Graphite retests each pull request alone, and its
  pull-request-info record drops `isInGraphiteMq` meanwhile. Queue state read
  only that flag, so #31667 in Forge-AI/monorepo printed `not queued ·
  landable` while it sat in the queue, which invites a duplicate enqueue.
  `QUEUED_TO_MERGE`, `WAITING_TO_MERGE`, and `FAILURE_HANDLING` mergeability
  statuses now read queued, and `pr status` prints `queued (failure
  handling)`. `pr watch` and the queue check `ship`, `stack rebase`, and
  `stack submit` run before pushing read the same status, so none of them
  pushes over a pull request in failure handling.

- **`worktree rm` no longer waits on a starved daemon under load.** The
  cleanup daemon ran every removal in the darwin background band: launchd
  started it as a `Background` process, and it demoted itself with nice 20.
  Each removal spawns about 45 short git, watchman, ps, and lsof probes, and
  each one inherited that band. At a load average near 50, every spawn cost
  three times what it costs in the default band. One removal took 30 to 45
  seconds, and a lane behind another lane's removal waited for both. Lanes
  wrap the call in `timeout 50`, so the SIGTERM surfaced as
  `ccx: worktree rm: context canceled`.

  launchd now starts the daemon as a `Standard` process. The daemon enters the background band itself, without
  the nice it could never undo, and leaves it for each command a client waits
  on. Its own passes and physical deletion stay in the background band.

- **Submits onto trunk wait out the merge queue's restack.** A pull request
  the queue parked on `graphite-base/<n>` after its parent landed was exempt
  from that refusal when the submit moved it onto trunk. On #31266 in
  Forge-AI/monorepo, graphite-app force-pushed its restack six seconds after
  `stack rebase` pushed the child onto `dev`, and the restack carried a replay
  of the landed parent. That submit now refuses too, and names the base to
  wait on.

- **The verdict names who overwrote a push.** When GitHub showed a head other
  than the one just pushed, the verdict waited 30 seconds and called it a
  `stale read`. It now reads the pull request's force-push events. A head
  someone else pushed reads `overwritten: <login> force-pushed <head> over
  the push of <ours>`, with no wait.

- **A merge queue replay of a landed parent no longer blocks the fix.** After
  a parent squash-landed, Graphite's merge queue restacked its child and
  replayed the parent's own commit beneath the child's, overwriting the head
  `stack rebase` had just pushed onto trunk. That is how #31266 in
  Forge-AI/monorepo came to carry a second copy of #31254. The next
  `stack rebase` refused the correct local head as `diverged`, and
  `ccx vcs push` refused it as `a divergence, not a rewrite`. Both now read a
  remote commit whose subject trunk carries with a ` (#N)` suffix, landed
  after the commit was authored, as work trunk already holds, and force the
  local head over it under a lease on the head they read.

- **Git `ccx vcs ship` leases over a branch's own rewritten history instead
  of replaying onto it.** In yasyf/cc-present on 2026-10-06, `viewed` was
  pushed, rebased locally onto its updated parent `code-src`, and shipped with
  `--no-commit --parent code-src`. Ship found `origin/viewed` off HEAD and
  reported `rebased 3 commit(s) onto viewed`: it replayed the stack onto the
  stale remote head, dropped the copy of viewed's own commit, and pushed the
  parent's commit above it as viewed's work. Ship now asks whether
  `origin/<branch>` is the branch's own history first, with the test
  `ccx vcs push` already uses: a head the branch's reflog reaches, its last
  publication receipt, or commits the stack carries patch for patch outside
  trunk. Such a head is force-pushed over with `--force-with-lease` on that
  exact commit, reported as `force-pushed <branch> → origin · replaced <sha>
  under a lease`, and a lease the remote has since moved past re-enters the
  retry, which fetches and classifies again. A remote head carrying a commit
  the branch never held still rebases as before. A branch rebased onto a
  trunk its pushed head predates is now published this way rather than
  refused; the refusal remains for a pushed head that also carries foreign
  work.

- **`ship --new-branch name` names the branch.** A bare `--new-branch` never
  consumed the next token, so `--new-branch name` filed the name as a path and
  ship refused it as `not a path`; only `--new-branch=name` worked. The
  positional after a bare `--new-branch` (or `--create`) is now its name, `--`
  keeps the positionals after it as paths, and a name that is also a path on
  disk is refused as ambiguous instead of guessed at.

- **`worktree rm` and the cleanup waits outlast a daemon replacement.** The
  first ccx after an upgrade stops the outdated cleanup daemon and starts its
  own, and the socket is missing until the new daemon listens. A `worktree rm`
  following a blocked job's retry, and the status polls of `worktree rm --wait`
  and `cleanup wait`, failed in that gap with `connect: no such file or
  directory`, though the job went on to finish. A missing or refusing socket during a poll
  is now read again for up to a minute.

- **A ship refused over a diverged parent names `ccx vcs ship --tip-only`.**
  A plain ship takes its downstack into the run. When another lane resets
  or rewrites a parent so its local head diverges from its published head,
  the ship stops. The refusal now ends with the command that ships the tip
  alone onto the parent's published head.

- **`stack submit` and `stack rebase` move a pull request the queue ejected.**
  Graphite keeps a pull request flagged in its merge queue after the queue
  ejects it, and the stack read that flag alone. An ejected pull request was
  kept at its ejected head as `unchanged since its last submit`, and
  `--parent` refused to move it with `is in the merge queue ... moving it
  would evict it`, while `ccx vcs pr status` read it out of the queue. The
  stack now settles a flagged or queue-labeled pull request from its merge
  activity, through the same reader `pr status` uses. An evicted pull request
  on trunk is also rebased onto the moved trunk instead of staying on its old
  base, so the queue gets a new head to admit.

- **A stack write proceeds when the run it was taking over has just ended.**
  Two callers could both find the same exited run whose push already matched
  origin. When one finished it and removed its state, the other failed with
  `adopt the run of ... mkdir .../adopt.lock: no such file or directory`.
  Taking over or reclaiming a run whose state is gone now prints
  `the stack rebase of ... ended meanwhile` and replans without it.

- **`stack rebase --parent` adopts an untracked parent.** Naming another
  lane's pushed branch as the parent was refused with `names a parent gt
  does not track` whenever gt had never tracked that branch in this clone.
  The run now tracks the parent on its nearest tracked ancestor, or on
  trunk, and stacks the child on it. A parent with no local branch is
  refused with the `git fetch` that brings it local.

- **Submits wait out the merge queue's restack.** After a parent landed,
  the queue parked its child on `graphite-base/<n>` to replay it onto trunk.
  A `ship` or `stack submit` that moved the child onto a new parent in that
  window pushed `graphite-base/<n>` to the new parent's head, and the
  queue's replay then dropped the new parent's commits from the child, as
  happened to #31036 and #31041 in Forge-AI/monorepo. The submit now refuses
  while a parked pull request's parent has landed, unless it goes to trunk,
  and names the base to wait on.

- **`ship --tip-only` ships while another worktree writes its parent.** A
  tip-only ship verified each ancestor's local ref in a `git update-ref`
  transaction, which locks that ref. When the parent's lane was amending or
  pushing its branch in another worktree, every attempt failed with `cannot
  lock ref` on the parent. A tip-only ship builds on its parent's published
  head, so it no longer locks, verifies, claims, or moves an ancestor's local
  ref. The same holds for another lane's branch that `stack submit` keeps at
  its published head.

- **`worktree add` accepts branch-shaped names.** `ccx vcs worktree add
  user/slug` refused any name containing `/`, so a lane could not name its
  worktree after its branch. The branch keeps its full name, and the
  directory under `~/.claude/worktrees/<repo>/` becomes `user-slug`, the
  form `stack new` and conflict workspaces already mint. `worktree rm
  user/slug` and `rm --path` remove it. Names with an empty, `.`, or `..`
  element are still refused.

- **`stack rebase --parent` leaves the new parent's lane where it is.** A
  run that does not push, whether `--no-push` or a stack with no pull
  requests, also rebased the new parent and every branch below it onto
  trunk, rewriting branches checked out in other worktrees. `--parent` and
  `--linearize` now move only the branches they name and those stacked above
  them in every run; the rest stay at their local heads, as a pushing run
  already kept them at their published heads.

- **Stack runs on disjoint branches of one stack no longer block each other.**
  A run locked its stack's bottom branch, even one that had already landed.
  A `ship --tip-only` in one lane then refused while another lane shipped a
  different branch, and kept refusing after that ship exited mid-run. A run
  now locks the branches it writes and refuses only beside a run writing one of them,
  naming that run's branches and the `continue --stack` and `abort --stack`
  commands. The next stack write discards an exited run once every branch it
  writes has landed or been deleted.

- **Stack runs refuse to publish onto a kept branch whose parent moved.**
  `stack submit` keeps another lane's branch at its published head. When
  the run also moved that branch's own parent, as after an amend below it,
  the run still pushed every branch above the kept one onto it, leaving the
  chain on the parent's replaced commit. The run now refuses before anything
  moves and names the kept branch, the branches it would have stranded,
  `--include <kept>`, and `--to <parent>`.

- **A mid-stack ship carries the published branches above it.** On the gt
  lane, `ship --amend` (or a new commit) on a branch with submitted children
  restacked the children locally but pushed and submitted only the downstack,
  so every child's pull request kept the parent's replaced commit. The
  isolated restack now takes each published branch above the shipped one,
  replays it onto the new head, and resubmits it under its lease; the report
  adds `resubmitted <branches> above <branch>`. `--tip-only` still leaves
  them where they are, and another lane's branches stay out unless
  `--all-lanes` is given.

- **Pushes after a restack send self-contained packs.** Every push ccx runs
  (`vcs push`, `ship`, `stack submit`, `stack rebase`, `stack drop`) now
  passes `--no-thin`. A thin pack deltas new blobs against bases it assumes
  the remote holds, and after a restack onto a newer trunk from a partial
  clone GitHub refused one with `(missing necessary objects)`. A
  self-contained pack can be larger, since its deltas only reach objects
  inside it. jj's `git push` takes no such flag and is unchanged.

- **Stack commands replay branches carrying landed commits.** After a bottom
  PR squash-landed, `stack rebase --parent` or `stack submit` could keep its
  child on the original parent commit and then refuse because the PR
  included work already on trunk. The plan now checks local and published
  heads for matching patches on fetched trunk, then replays the affected
  branch and its descendants in the run. This also applies to
  `stack rebase --linearize` and `ship` ancestors. Replay starts at the
  landed parent's head, dropping the landed commit. `ship --tip-only` still
  keeps every published ancestor; queued branches and another lane's pinned
  branches follow the same rules as before.

- **`ship --parent` tracks local parents from Graphite's open PR records.**
  A parent published from another clone could exist locally without gt
  tracking it, causing ship to refuse. ccx now follows the newest PR
  version's recorded parent until reaching a tracked branch or trunk, then
  tracks the chain before the shipped branch. The report names each
  adoption and PR. A local parent with no open PR record still needs manual
  tracking or `--no-gt`; a recorded parent missing locally is named for
  fetching. A missing requested parent still gets gt's own refusal.

- **Graphite pushes retry remote failures once and name rejected refs.**
  GitHub could reject a new ref with only `failed`, buried under transfer
  progress, even though a later push succeeded. Ship and stack publication
  now repeat the same atomic push once when every ref rejection comes from
  the remote and no reason ends in `declined`. Each ref keeps its lease, so
  a concurrent move is refused as stale. Policy declines are not retried.
  The push verdict drops transfer progress and reports
  `the remote rejected <ref> (<reason>)` alongside the remote's diagnostics.

- **`ccx vcs worktree add` restores branches the remote still holds.**
  After a lane's local branch was removed, recreating it could cut from trunk
  even while its pull request remained open. ccx now asks the remote for
  `<name>`, fetches that branch, and checks out its head without setting an
  upstream. The restored branch follows the same gt lane rules as an existing
  local branch. The summary reports `existing origin/<name> at <sha>` when
  using `origin`.

- **Graphite submits confirm the recorded pull request head.**
  After a restack push, Graphite could accept the submit while its newest
  version still named the old head, causing merge preflight to refuse the PR.
  Both `ship` and `stack submit` now read back updated PRs and resubmit those
  whose recorded head differs from the pushed head. ccx makes at most three
  reads, waiting one second and then two seconds before resubmitting. If the
  heads still differ, the error names each PR, its recorded and pushed heads,
  and `ccx vcs stack submit` as the command to rerun. Newly created PRs are not
  read back.

- **`ccx vcs stack new` adopts published parents automatically.**
  On the Graphite lane, creating a thin lane from a full checkout now adopts
  a parent held only in that checkout without requiring `--published-parent`.
  Publication checks and bounded deepening still apply, and the adopted
  parent stays frozen. If the parent has no publication, the refusal names
  `ccx vcs stack submit` from its working copy and
  `ccx vcs stack new <child> --parent <parent> --full-history` from a full
  checkout. Outside the Graphite lane, it names the full-history command.

- **`ccx vcs worktree add` cuts from the fetched remote trunk.** A bare
  `git worktree add` branched from the caller's HEAD, so a lane cut from a
  checkout whose local trunk sat behind origin started on a stale base. Git
  worktrees now fetch the remote's default branch and cut `<name>` from its tip
  without moving the local trunk or setting an upstream; an existing branch
  `<name>` is checked out as it stands, and a repository with no remote cuts
  from HEAD. jj workspaces start on `trunk()` after `jj git fetch`. The summary
  names the base commit, and `ccx vcs stack new` now names its base commit too.

- **Stack commands finish abandoned publication runs after a successful push.**
  When a stack rebase process exits after pushing, peer `ccx vcs ship` and
  `ccx vcs stack submit` now finish its publication before proceeding.
  The run must belong to the same host and have no conflict. Its saved push
  targets must still match `origin`. A live process or missing push targets
  still cause a refusal. `--dry-run` reports the pending recovery.

- **Stack submission tolerates deleted Graphite base branches.**
  When Graphite moves a pull request off `graphite-base/<n>`,
  `ccx vcs stack submit` no longer aborts if the branch disappears between
  listing and fetching remote heads. If Graphite still reports an already
  deleted base, the push leaves it deleted and submits the pull request on
  its current base, or trunk when its parent has landed.

- **`ccx vcs stack rebase --parent` accepts untracked branches.** A branch
  Graphite did not track, or tracked without a parent, previously failed with
  `gt state has no parent for <branch>`. The command now plans it from its
  fork point on the remote trunk and replays it onto the named parent.
  Graphite records are written only after planning succeeds; `--dry-run`
  leaves them unchanged.

- **Graphite `ship` accepts an earlier raw push without a tracking reflog.**
  Clones that fetch only trunk could refuse a branch already pushed from the
  same checkout with `fatal: bad revision` or a remote-changed error. The retry
  now leases on the remote head when this repository pushed it, the branch
  descends from it or the branch's own reflog holds it after a rewrite. Ship
  still refuses a remote head meeting none of those checks.

- **`ship --parent <base>` skips the hooks when the clone names no trunk.** A
  checkout without `refs/remotes/origin/HEAD`, such as a partial clone that
  fetches one branch, used to run the full prek suite for a branch bound for a
  pull request. That suite can take minutes on a cold Go lint pass. The default
  now reuses the publication preflight: once it accepts the GitHub repository
  and the explicit base, the commit and push skip the hooks, as they do for any
  other pull request branch. A ship from a detached HEAD with `--new-branch`
  gets the same default. With no pull request requested, `--no-pr`, or
  `--no-push`, a clone without a trunk still runs the hooks. A commit straight
  onto a known trunk still runs them, and `--verify`, `--no-verify`, and
  `--yolo` still decide when given.

- **`ccx vcs stack submit` keeps a published branch on its old trunk base only
  when trunk's own merge rules agree.** The clean-merge check and every
  `git replay` now read `.gitattributes` from the tree they merge onto, not from
  the working copy. The check also covers each branch stacked on the one it
  keeps. Forge-AI/monorepo's #22400 printed `merges cleanly onto dev` while two
  `merge=binary` schema files conflicted with dev and its child #22402 had a
  modify/delete conflict, leaving the stack 225 commits behind.

- **`ccx vcs stack rebase` moves a cleanly replayed branch's local ref onto
  its published head.** The same-commits check behind the move compares patch
  ids without diff context, so upstream edits next to a branch's hunks no
  longer read as other changes. #29481's checkout stayed on its old head after
  its replay published `2a7f4bde`. A branch that still keeps its source is
  reported as `kept local <branch> at <sha> instead of its published head
  <sha> (<reason>)`.

- **`stack rebase` and `stack submit` retarget pull requests onto their parents.**
  An open pull request could remain based on another branch after a rewrite,
  with only `base X ≠ parent` in its verdict. ccx now retargets it onto the
  recorded parent and reports `retargeted onto <parent> from <old base>`.
  If GitHub refuses, the verdict names the exact `gh api` command to finish
  the move and includes the error.

- **`stack rebase` and `stack submit` follow republished parents in thin stores.**
  After a source checkout amended and republished an adopted parent, a child's
  rebase or submit in the thin store could refuse with
  `holds commits this lane has never held`. ccx now follows the pushed head
  when the store's branch still matches its adoption mark, updates the mark
  and frozen Graphite record, and replays the child onto it. `--dry-run`
  reports the move without changing refs. The parent is never pushed from
  the store; a branch moved away from its adoption mark still gets the refusal.

- **`ship` accepts paths whose deletion is already staged.**
  Naming a path already removed from the working copy and index caused
  `git add -A -- <path>` to fail with `pathspec ... did not match any files`.
  ccx now leaves these paths out of the add when HEAD still holds them, and
  the commit takes the staged deletions. A path in neither the working copy,
  the index, nor HEAD still fails in Git as a typo.

### Changed

- **Thin stores share the source checkout's cc-notes records.** Before ccx
  installs a new store, it runs `cc-notes storage bind --source <checkout>`
  inside it. Lanes then read and write the source repository's notes and
  tasks while keeping their own HEAD, branches, and files. Creation needs a
  cc-notes release with `storage bind` and installs no store when binding
  fails. Each later `--thin` lane runs the same bind against the existing
  store, which cc-notes accepts only when the store already uses that
  checkout's records, so a store bound to another checkout of the same
  remote is refused, never rebound. A store created before this change
  is refused until `cc-notes -R <store> storage bind --source <checkout>`
  binds it once; ccx never binds an existing store itself.

- **`# ccx:raw` runs any guarded Bash command as written.** Every blocking
  guard and rewrite in the pack now skips on captain-hook's `Annotated("raw")`:
  the `grep` and `rg` searches and their transcript and dependency steers, the
  `cat`, `ls`, `find`, `head`, `sed`, `curl`/`wget`, and `ccx format` rewrites,
  the `ccx` head/tail repipes, and the existing `git`/`jj` reads and
  `git worktree remove` block. The marker counts only in a real shell comment,
  so a quoted `'# ccx:raw'` argument does not escape, and
  `CAPT_HOOK_CCX_RAW=1` still covers a whole session. The pack, its CI, and the
  plugin dependency now require `capt-hook` 12.77.0 or newer.

- **Guard-pack messages and rewrite notes are static and short.** Every block,
  nudge, and rewrite note is at most two sentences and 300 characters, names the
  command to run, and no longer echoes the command it rewrote. Hand-rolled
  argv and regex parsers for `find`, `sed`, `head`, `curl`, `wget`, `grep`,
  `rg`, and `git worktree remove` are replaced by command schemas, and the
  `gt restack` rewrite is dropped because the captain-hook graphite pack
  already provides it. CI now runs `capt-hook` 12.74.0 or newer, whose lint
  grades every hook.

### Added

- **`ccx vcs pr status` shows each pull request's CI, approval, and verdict.**
  Every line now carries the checks on the head, read as `ci green`,
  `ci red:` with the failing check names, `ci pending: N running`, or
  `ci none`. It names the approval as GitHub's `reviewDecision` counts it,
  with the approvers' logins. It ends in one verdict, which is `landed`,
  `queued`, `landable`, or `blocked:` with every cause, such as
  `blocked:ci-red,unapproved`. `--json` adds `ci`,
  `approval`, and `verdict` objects. The shared pull request poll now also
  reads each pull request's draft state and latest reviews, in the same
  batched GraphQL request.

- **GitHub reads can run on a GitHub App's quota.** When
  `~/.config/ccx/github-app.toml` names an app (`client_id` and a
  `private_key_command` that prints its key), the reads behind `vcs status`,
  `vcs pr status` and `watch`, `vcs reviews`, `vcs info`, and ship's CI watch
  use a read-only installation token for the repository instead of the gh
  user's. Tokens are cached per installation under the user cache dir and
  shared by every ccx process. Writes stay on the user. Reads also stay on
  the user when the app is not installed on the repository, when minting
  fails, or when `GH_TOKEN` or `GITHUB_TOKEN` is set. `ccx vcs auth status`
  prints which identity each repository's reads and writes use, along with
  each identity's remaining GraphQL quota.

- **`ccx vcs stack new <name> --thin` creates sparse agent lanes in a shallow store.**
  Lanes are linked worktrees of the ccx-owned clone at
  `~/.claude/stores/<key>/<repo>`; ccx never deletes the store.
  Store keys keep non-default ports and path case; local origins stay as
  given after cleaning.
  Lanes cut from inside the store are sparse like their caller.
  Every lane checks out tracked top-level `.claude` and `.agents` alongside
  root files and selected directories, without running Git hooks, project
  hooks, or setup scripts or installing dependencies.
  `CCX_STACK_NEW=thin|full` selects the default; `--thin` and `--full-history`
  select it explicitly. `--depth` sets history depth on first creation, and
  repeatable `--include` adds directories. `--published-parent` adopts a
  verified parent published onto trunk and freezes its head in the store.
  ccx refuses a divergent store-owned same-named parent before changes,
  naming both commits; all store push paths refuse branches marked as
  adopted, even after interrupted adoption.
  Keep thin mode opt-in per agent: source-local cc-notes are unavailable in
  the independent store, lane notes stay there without copying or syncing,
  and source notes remain untouched; do not set `CCX_STACK_NEW=thin` globally.

  `--deepen` permits explicit deepening in doubling steps, bounded by
  `--max-depth`. Rebase, submit, restack, and ship refuse incomplete ancestry
  before anything moves and name the fetch needed to deepen. After each push
  ccx makes from the store, it records the lane's remote-tracking ref with
  `update by push`, preserving leases while the fetch refspec stays limited
  to trunk. `worktree rm` removes lanes through the store's registry and the
  existing macOS cleanup daemon; unpushed branches remain in the store.

- **`ccx vcs stack restack --parent <branch>` changes a git branch's parent.**
  It fetches and replays the branch onto `origin/<branch>`, starting at the
  later of its fork points on the new parent and its pull request's old base.
  Fork points on separate lines of history are refused before anything moves.
  With an open pull request, it pushes using the same rules as `ccx vcs push`,
  then retargets the PR, so it never shows the old commits against the new
  base. Without a pull request, the rebase stays local. A conflict stops in a
  workspace for `ccx vcs stack continue` or `ccx vcs stack abort`; continue
  also finishes the push and retarget. A branch whose own commits already
  start at the parent's head is published and retargeted without a replay.
  This replaces the raw rebase and PR base edit needed to move
  `yasyf/cc-remote#6` from `main` onto `ccr-core`, the branch of parent PR
  #10. The flag refuses on Graphite and jj, when moving trunk, or when the
  parent is the branch itself.

- **`ccx vcs stack rebase`, `restack`, and `submit` can stop at a branch.**
  `--to <branch>` leaves branches above `<branch>` out of the run. In
  Forge-AI/monorepo, a dry run from `yasyf/v3-b2-net/forge-dns-2` also
  planned b2-data's `sanddb`, `restate`, and `rsw-cp`, stacked above
  `yasyf/v3-b2-net/valkey`; `--to yasyf/v3-b2-net/valkey` stops at b2-net's
  tip. Each seed keeps its downstack; of its upstack, only the branches
  `<branch>` sits on, and `<branch>` itself, join. The checked-out branch and
  every branch `--parent`, `--linearize`, or `--landed` names must be
  `<branch>` or sit below it. Trunk,
  untracked branches, and `--to` with `--all-lanes` are refused; `restack`
  accepts the flag only on the Graphite lane. Runs without `--to` are unchanged.

- **`ccx vcs pr state` prints shared pull request records as one JSON object.**
  Pass PR numbers, repeatable `--lane-prefix` values, or both; each lane's
  result includes its open PR numbers and their records in the same read.
  `--repo owner/name` selects another repository. If a read needs to poll
  while GitHub is rate-limiting requests, it fails naming the next probe;
  `--wait 10m` allows waiting through probes for up to ten minutes.

- **Pull request readers share one cache per repository across processes.**
  `internal/prstate` stores it at
  `~/Library/Caches/cc-context/prstate/<owner>/<repo>/state.json` on macOS,
  using `os.UserCacheDir` and ignoring `$CLAUDE_PLUGIN_DATA` so plugin and
  shell processes share it. A reader needing fresh data polls under
  a file lock for all PRs leased in the last 15 minutes. Other readers reuse
  records younger than 30 seconds; a read needing an uncached PR waits out
  the rest of that interval. Cached PRs with a confirmed landing stay out
  of later polls. On 2026-09-30, GitHub applied secondary burst limits to this
  machine three times while `pr watch`, `pr status`, `ledger.py` refresh and
  watch, and hand-written `gh` loops spent the same user's budget independently.

- **`ccx vcs pr watch` streams pull request transitions until they land.**
  Events are `queued`, `ejected`, `conflicting`, `red`, `green`, `approved`,
  `approval-dismissed`, `new-head`, `landed`, and `closed-without-squash`.
  Reads use the shared pull request cache, including its rate-limit backoff.
  `--until landed` exits `0` when all land, `1` if any close without landing;
  `closed` exits `0` once all close; `never` keeps watching. `--stack` selects
  the current Graphite downstack; `--lane-prefix` re-reads matching branches
  each poll so new PRs join. `--state` with `--once` persists snapshots for a
  caller's own polling loop. Line-per-event output feeds Claude Code's
  Monitor. Forge-AI/monorepo #27949 was ejected from the Graphite merge queue
  on a merge conflict, and nobody polling every 5–30 minutes noticed.

- **`# ccx:raw` runs a git, jj, or gt command as written.** The capt-hook VCS
  guards rewrite a bare `gt restack` to `ccx vcs stack restack` and
  whole-patch `git diff`, `git show`, `jj diff`, and `git log -p` calls to
  their `ccx vcs` views, and nudge a manual `gh run watch` toward
  `ccx vcs ship`. A trailing `# ccx:raw` comment on the command, or
  `CAPT_HOOK_CCX_RAW=1` set for the session, now skips all of them, so a
  deliberate raw call is never swapped out from under its author. The
  captain-hook graphite pack honors the same marker.

- **A stack rebase regenerates conflicted generated files itself.** A
  repository lists its generated files and the command that rewrites them in
  a committed `.ccx.toml`, one `[[generated]]` table per command:

  ```toml
  [[generated]]
  paths = ["api/src/gql/schema.generated.*"]
  run = "yarn grats"
  ```

  When every file a replayed commit conflicts on is listed there, `ccx vcs
  stack rebase`, `restack`, and `submit` resolve the stop without a human.
  Each listed file starts from the replayed commit's copy. Each owning
  command runs once from the conflict workspace's root, with every variable
  `git rev-parse --local-env-vars` names unset, `GIT_DIR` and
  `GIT_INDEX_FILE` among them. The listed files are staged and the rebase continues.

  Each staged file prints a `regenerated <path> · <command>` line. A stop
  that also conflicts on another file waits for the human as before, and
  `ccx vcs stack continue` reruns the commands for the listed files once the
  rest are resolved. A command that exits nonzero, leaves a conflict marker,
  or writes a file outside its `paths` stops the run with its exit code and
  stderr tail and commits nothing. `--dry-run` names, per branch, the
  commands a conflict runs. No git config, hook, or merge driver is
  involved.

### Changed

- **`ccx vcs stack submit` leaves another lane's branch at its published
  head.** A branch checked out in another working copy that the submitted
  branch sits on is kept at the head its pull request shows: it is neither
  replayed onto trunk nor pushed, and the branch above it is published onto
  that head. The run says so: `keeping <branch> (checked out in <path>) at
  their published heads`. A held branch nothing own sits on is skipped as
  before. In Forge-AI/monorepo, a submit from `yasyf/v3-l21-dev-check/check`
  on 2026-10-01 printed `skipping yasyf/v3-l01-release-start/start (checked
  out in …)` and then replayed and force-pushed that branch and
  `yasyf/v3-l31-release-cli-verbs/verbs` with it, rewriting #28669 and
  #28662 from a lane that owned neither: once every member was skipped the
  run fell back to the whole stack, and the tip's receipt pulled its
  published parents back in. A held parent that was never pushed is refused,
  since there is no published head to stack on.

- **`ccx vcs stack continue` moves the source branch onto the resolution it
  published.** A branch replayed through a conflict the run's workspace
  resolved is moved onto its published head once the push lands, like any
  cleanly replayed branch; the resolved patches differ from the source's by
  construction, so that difference no longer leaves it `on their sources`.
  The earlier read kept Forge-AI/monorepo's `sentry-graphql-fingerprint`
  checkout a commit behind #28635's head after a `ccx vcs ship --tip-only`
  conflict was resolved.

- **`ccx vcs pr status` and `pr state` serve a backoff-refused read from the
  cache, marked stale.** When GitHub's rate limit refuses a poll past the
  wait a command allows, records the cache already holds are printed with
  `stale, polled <time>` on each `pr status` line and a `stale` object in
  `--json` and `pr state` output naming the poll time, the next probe, and
  the backoff's reason. A pull request the cache never polled, including one
  only a push recorded, still fails naming the next probe.

- **The cleanup daemon retries a transient blockage on its own.** A job
  blocked on `activity` or `watchers` — a process census or watcher read
  that failed (`read its arguments: input/output error`, a one-off watchman
  census), or a holder that may leave — retries after 30 seconds, doubling
  per consecutive transient block up to ten minutes, instead of
  waiting for a hand `ccx vcs cleanup retry`. That covers a payload's
  deletion admission too, which proves the payload idle afresh on every
  attempt. Every other reason still waits
  for the operator. A deferred removal whose tree is gone finishes once git
  no longer registers it, and names `git worktree prune` while it does.

- **`ccx vcs pr watch` and `ccx vcs pr status` read through the shared cache.**
  A poll fetches Graphite's `pull-request-info` once for the leased PRs and
  batches GitHub GraphQL reads in chunks of 40 PRs. Newly discovered lane PRs
  get a follow-up batch within the same read. `pr status` gets labels,
  merge activity, squash comparisons, and conflict evidence from that poll,
  removing its separate REST label listings, comment reads, and per-PR reads.
  A missing PR is dropped from the batch and reported by number.

- **Rate-limit backoff is shared, and a cheap probe checks for recovery.**
  After a `403`/`429` rate-limit response, the next probe waits for the delay
  GitHub names capped at two minutes, or one minute if no wait is named.
  Each refused probe uses the same rule; a successful probe resumes
  polling. A GraphQL quota below 100 waits for its reset. `pr watch` prints
  `rate-limited until <next probe>` and sleeps until then; `pr status` waits
  through probes for up to ten minutes.

### Fixed

- **`stack submit` submits parents held by worktrees of the same lane.**
  After `ccx vcs worktree add pr-comment-parity`, running
  `ccx vcs stack new dry-run-plan-picture` inside that worktree made the
  child's first submit skip its parent with `stack submit: keeping
  pr-comment-parity (checked out in …/pr-comment-parity) at their published
  heads — another lane owns them; pass --include <branch> to submit one
  anyway`. Rerunning with `--include pr-comment-parity` pushed both.
  `stack new` now records the source's lane when the child is cut onto the
  non-trunk branch checked out there, as an id that dies with the worktree
  and so never passes to a worktree recreated at the same path. The child can submit its parent without
  `--include`; branches held by other lanes are still skipped or pinned at
  their published heads.

- **`ship --tip-only` reads ancestors at their published heads.**
  A tip-only ship could refuse on another lane's ancestor with
  `ccx: stack rebase: yasyf/rth-since-app-reads has diverged from
  origin/yasyf/rth-since-app-reads (local cba9ff579569, remote 51764c443962)
  — someone pushed to it; reconcile the two by hand, then re-run`, despite
  its dry run promising to push no ancestor. The snapshot now takes every
  tip-only ancestor, and every branch pinned as another lane's, at its
  published head without comparing its local head. For these branches, the
  planner drops a publication receipt the rewritten remote no longer replays
  and restores the parent from Graphite's record instead of refusing. The
  dry run and real run share the ancestor rule. The ship pushes only the tip
  onto its parent's published head.

- **`worktree rm` discounts copied requester arguments in its launchers.**
  On macOS, a removal wrapped in `timeout` or `gtimeout` could refuse with
  "in use" because the wrapper's arguments named the worktree. The guard
  already discounted the requester's own arguments; it now also skips only
  their trailing copy, excluding `argv[0]`, in each launcher along the
  unbroken parent chain, matched by pid and start time. Arguments before
  that tail still count when they name the tree. Without a named requester,
  the chain starts from the calling process. Working directories and open
  files still count, as does a parent started with other arguments.

- **`worktree rm` follows the daemon's own retry of a transient blockage.**
  A removal whose activity check failed on a process that was mid-exec, such as
  `inspect pid 11025 (bash): read its arguments: input/output error`, used to
  fail the command even though the daemon re-probes such a job itself 30
  seconds later. `worktree rm` now polls the job through that retry while it
  is due within the two-minute handoff, and succeeds once the tree leaves its
  path. `cleanup wait`, `worktree rm --wait`, and the daemon's `Wait` keep
  waiting through a self-retrying blockage instead of returning it. A
  blockage's `retry_at` names the next re-probe in `cleanup status` and in the
  error text. The daemon now stops re-probing after six transient blocks in a
  row (`RetryLimit`), and then the job waits for `cleanup retry`. The wire
  protocol moves to 3.

- **`stack submit` no longer calls a pull request Graphite does not track
  `mergeable`.** After a parent landed, `stack submit` exited 0 and printed
  `parent dev · mergeable` for a green, approved pull request that Graphite's
  server-side stack graph still hung off the landed parent: its
  `mergeability-status` carried no row for it, `stack-enqueue` read it as
  untracked, and the submit skipped it as "unchanged since its last submit" so
  nothing it did could reach Graphite's record. The verdict now asks Graphite
  for the mergeability of every open pull request it pushed, giving Graphite
  20 seconds to take a fresh push in. A pull request that stays absent prints
  `untracked by graphite` in place of `mergeable`, naming the parent
  Graphite last recorded for it. `stack submit` then republishes it with a new
  head, the same tree, parents, author, and message under a later committer
  date, restacks what sits above it, re-checks, and prints what it repaired.
  When Graphite still does not track it, `stack submit` exits non-zero naming
  the pull request and that parent. `stack rebase` and `stack continue` exit
  non-zero for an untracked pull request without repairing it.

- **Stack publication refuses a push that makes GitHub merge an open PR.**
  Reordering a stack with `stack rebase --linearize` could push a branch onto
  a head that already held its child's head while the child's PR still
  targeted it, and GitHub reads that PR as merged. On 2026-10-02 this merged
  Forge-AI/monorepo #29429-#29431 into #29428's branch within 3 seconds and
  deleted their head branches. `stack rebase`, `stack submit`, and `ship` on
  the gt lane now check every open PR in the push plan whose planned parent
  differs from its current base, and refuse when that base is also pushed and
  its new head holds the PR's new head. The refusal comes before pre-submit
  and the push, so no ref moves and no base changes, and it names each PR as
  `#<n> (<branch>) into <base>` with the `gh pr edit <number> --base <trunk>`
  to run first. Reorders that never put a branch below the base its PR
  targets, such as linearizing two sibling PRs, still push.

- **Cleanup shutdown bounds Git work, and pause holds the whole queue.**
  Every relocation Git command has a configurable budget, one minute by
  default. Reads cancel on shutdown; streamed Git reads stay bounded even
  when a descendant keeps stdout open. Mutations finish or time out before
  the worker yields at a saved phase. Jobs resume there after restart;
  timeouts retry with the existing backoff. Captured error output has a
  byte limit. Cancellation signals only direct children, including watcher
  census commands; no cleanup subprocess is signalled as a process group.
  Descendants are left alone, with a bounded wait for their output pipes.

  Pause stops preparation, relocation, and deletion. The daemon rejects
  removals, adoptions, and deferred releases before Git work, naming
  `ccx vcs cleanup resume`. Queued jobs keep their phases; `stack continue`
  keeps completed work for a retry after resume.

  Protocol 2 adds `paused`; `cleanup status`/`cleanup wait` refuse a
  protocol-1 daemon until the next queue-changing command replaces it.

- **`worktree rm --wait` bounds its wait requests.** After removal, it uses
  the same read-only polling as `cleanup wait`: one bounded hello and a 10s
  limit per status request, replacing the server-side wait with no deadline.
  It reports `deleted` only once the payload is gone and still reports
  blockages. A job that disappears after the removal receipt is missing or
  damaged (exit 1), never `done` or `not found`.

- **Concurrent `ccx vcs pr status` and `pr state` readers no longer queue 30
  seconds apiece.** A reader asking for a pull request the last poll did not
  read slept out the 30-second poll interval while holding the cache's lock, so
  every other reader on the machine waited behind it, and each one with a new
  pull request added another 30 seconds. Three concurrent readers took 18, 50,
  and 81 seconds while GitHub answered in 3, and the landing desk's
  `ledger.py summary` and `pr status` calls hit their timeouts. A reader now
  records its lease, sleeps without the lock, and is served by the next poll
  any reader sends. When that poll failed, the waiting reader returns its
  error, naming when it failed and when the next poll goes out, and sends no
  poll of its own before then.

- **A busy cleanup daemon no longer hangs `stack continue`, `stack abort`, or
  `worktree rm`.** The daemon runs one removal at a time, and a handoff
  waited on it with no deadline. Under heavy load, one `worktree rm` held the
  worker for eleven minutes while a `stack continue` waited behind it. A
  handoff now gives up after two minutes and says the daemon is busy;
  `continue` and `abort` keep their run, and running the command again rejoins
  the job. Each read-only git command a removal runs is bounded at a minute,
  and one that times out blocks its job with the transient `timeout` reason,
  retried with the same backoff as a failed watcher read. The watcher and
  process probes now kill their whole process group at their deadline and
  stop waiting on pipes a descendant still holds, so the 10 s and 30 s
  limits hold.

- **Cleanup status and wait no longer replace the daemon.** Both use bounded,
  read-only requests to the running daemon, including older versions with the
  same protocol. `cleanup wait` polls status with a 10s limit per request and
  backoff up to 1s between polls. It succeeds only when a poll shows the job
  `done`. If a job it has seen disappears, it exits 1 and names the job and
  its last seen phase. If the daemon lists the record as damaged, the error
  includes the damage; otherwise, it says completion cannot be proven because
  the job may have finished and been pruned, or its record was lost. A job
  never seen stays "not found" (exit 3). `cleanup status`, `cleanup wait`, and
  `cleanup retry` reject an empty job ID, so `cleanup status ""` no longer
  prints the whole queue.

  Queue-changing commands that reach the daemon (`ccx vcs worktree rm`,
  `ccx vcs cleanup pause`/`resume`/`retry`/`adopt`, and deferred removals)
  now hold the daemon's serve lock under the start lock while installing the
  program copy and applying the `LaunchAgent`, until apply returns. Every
  daemon version holds the serve lock for its whole life. A vacancy check
  alone left a race: a daemon could start before install and have its program
  replaced and its `LaunchAgent` reloaded underneath it. If another daemon
  takes over the socket before the stop or takes the serve lock first, the
  command installs and applies nothing and stops nothing. It waits up to the
  agent timeout for that daemon to answer, then uses a current daemon or
  reports an error saying it was left running.

  Before sending hello under the start lock, the command reads and keeps the
  kernel peer process and user IDs and the process's kernel unique ID on
  that connection. On macOS, this is `p_uniqueid`, read through the existing
  `proc_pidinfo` helper. The reply proves the saved identity belongs to the
  process that answered. Before sending the stop, the command checks that
  the shutdown connection's kernel peer matches the saved process ID and
  the client's user ID, with the same kernel unique ID. The kernel never
  reuses that unique ID within a boot, so neither a reused process ID nor a
  clock step, even one that repeats the old start time, can make a different
  process match. No start time or clock is compared.

  It sends nothing on other connections and never retries the stop on a new
  one. This works with older daemons without a wire protocol change. If the
  unique ID or peer credentials cannot be read, including on hosts other
  than macOS, or the hello's process ID differs from the kernel's, the command
  reports that the daemon could not be verified. It leaves the daemon
  running and stops, installs, and applies nothing.

  After a verified stop, the socket wait also ends if a different process
  answers; the command still confirms the outdated daemon's exit before
  replacing its program copy, so a stop timeout leaves the old copy intact.
  Apply has a 15s timeout; a starting daemon now waits up to 30s for the serve
  lock, up from 2s, so it can wait out the apply that launches it. A daemon
  that closes without replying, never sends its hello, or holds the serve lock
  behind a refusing or missing socket is still probed again under the start
  lock. If it still does not answer, the command reports an error before any
  install or apply.

  After the v0.67.3 upgrade, status replaced the v0.67.2 program and requested
  shutdown; while draining a roughly 15-minute relocation, the daemon accepted
  each new connection and closed it at once without a reply. Status saw an
  empty reply, and the shutdown wait never saw a refusal, causing status to
  time out.

- **Transcript, dependency, and root-manifest guards stop blocking unrelated
  searches and subproject manifest reads.** Transcript matching now covers
  session and subagent transcripts and their containing directories, including
  globs, while excluding persisted tool results, memory notes, and subagent
  metadata. When an undeclared flag triggers fallback parsing, declared option
  values such as `-g '!**/node_modules/**'` stay out of the search targets.
  Bare `cat pyproject.toml` and `cat package.json` calls are blocked only when
  the effective cwd, including any preceding `cd`, is the git toplevel.
  Subdirectory and non-repository calls run, while the justified transcript and
  dependency blocks from the session remain covered by regression tests.
  Recursive `grep` and `rg` searches now run raw when every searched directory is
  scratch under a system temp root or a `tmp`, `temp`, `scratch`, or `scratchpad`
  ancestor and lies outside any git or jj repository. Scratch directories inside
  repositories retain their guards. Glob operands that reach transcripts and
  positive `--glob` selectors targeting dependency source still block.

- **`ccx vcs ship` finishes a pull request restate over GraphQL when REST is
  rate limited.** GitHub can refuse the REST `PATCH` with a secondary rate
  limit while the GraphQL budget is untouched, which failed the ship after its
  push and submit had landed. A rate-limited restate now looks up the pull
  request's node id and sends `updatePullRequest` with the same stated fields.
  When both refuse, the error names the GraphQL commands beside the REST ones.

- **A failed probe no longer strands a clean, pushed worktree.** A Watchman
  command that outlived its 10s bound, and a process whose arguments the kernel
  could not produce (`input/output error` while it replaced its image), refused
  `ccx vcs worktree rm` or blocked its cleanup job. Both now count as a failed
  probe, like a timed-out `ps` or `lsof`. The activity guard finishes its scan
  past an unreadable process and still refuses any holder it finds. When it
  finds none, the removal goes ahead if the tree has no uncommitted changes and
  a remote-tracking ref holds its head. Otherwise it is refused as before.

- **A child Graphite parked on `graphite-base/<number>` restacks with its
  parent.** When a parent's submit moved a child's pull request onto its
  temporary `graphite-base/<number>` base, `stack rebase` and `stack submit`
  read that base as the child's real parent. They left the child and everything
  above it in place, and suggested `gt track --parent graphite-base/<number>`,
  which would re-parent the child onto the parent's old tip. Such a base now
  counts as agreeing with the gt parent when gt last submitted the child on
  that parent, so the child is replayed and resubmitted onto it and Graphite
  moves the pull request back. A child last submitted on another branch, or
  never submitted from this clone, is still left in place, now naming the
  branch it was submitted on.

- **A worktree removal survives a process listing that times out.** Naming or
  retiring a tree's watchers, and checking that the cleanup folder is
  unwatched, runs `ps` and `lsof` under a bound, now 30s rather than 5s, and a slow
  process table left the cleanup job blocked at `prepared (watchers)` until a
  manual retry. A timed-out listing is now a warning. The job moves the tree
  when a remote-tracking ref holds its head, and the activity guard still
  checks it, discounting no watcher, after a fresh check for uncommitted
  changes. A head no remote-tracking ref holds keeps
  the job blocked, naming that head. The wait for a stopped fsmonitor daemon
  to exit keeps its 5s budget however slowly each listing answers.

- **A stack rebase never replays a parent's commits as the child's own.**
  When a parent's lane rewrote and pushed it from its own working copy, the
  child could sit on a head of the parent that neither the local branch, gt's
  recorded parent revision, nor the local reflog remembered. The rebase then
  fell back to the merge base with the parent's current head and replayed the
  parent's old commits along with the child's, and `ship --tip-only` pushed
  them. The rebase now also reads the fork point from the reflog of
  `origin/<parent>`, which records each head a fetch saw, and takes the
  furthest of the two. When neither reflog places a branch that stays on that
  parent, it refuses, naming gt's recorded revision, the parent's local and
  published heads, and the `git rebase --onto` and `gt track --parent`
  commands that fix it. A branch leaving the parent, landed or named away by
  `--parent`, keeps the merge-base fallback.

- **`ccx vcs ship --no-push` fetches the trunk before a Graphite restack.**
  A stale `origin/<trunk>` could make a published parent look off its parent.
  The restack replayed it onto the older trunk as a second copy of its own
  commit and moved the child onto that copy. Ship now fetches that ref and
  re-reads Graphite state before the in-place restack. The fetch moves no
  local branch or working copy. If it fails, the commit remains and the error
  directs the caller to `ccx vcs stack restack` once the fetch succeeds.
  A `--no-push` ship that needs no restack still makes no network call.

- **`ccx vcs ship --amend` leases on the branch's own last push after a local
  rebase.** On the plain-git lane, an amend after rebasing refused with
  `does not match the pre-amend head` because the lease named the rebased
  commit, which had never reached the remote. Ship now reads the remote
  head with `git ls-remote` and leases on it when it matches the pre-amend
  head or a local commit reachable from the branch's reflog, without
  fetching. A foreign head still refuses with
  `origin/<branch> is not a head <branch> has held`, even after a fetch;
  `--expect-remote` remains the explicit override. Ship and `ccx vcs push`
  also now share the remote resolver, completing #209's fix by using
  `origin` for `branch.<name>.remote = .` instead of failing with
  `fatal: invalid refspec '+refs/heads/feature:refs/remotes/./feature'`.

- **`ccx vcs push` fetches only the branch it moves and the trunk.**
  In Forge-AI/monorepo on 2026-10-01, a push stopped with
  `push: git fetch origin: git: exit status 128: fatal: couldn't find remote
  ref refs/heads/yasyf/v3-bg-pulumi-base`. Origin's fetch refspecs still named
  that deleted branch, so the fetch blocked a push of an unrelated branch.
  Push now asks `git ls-remote` for its branch and the trunk named by
  `origin/HEAD`, or by the remote's own `HEAD` when `origin/HEAD` is unset,
  fetches only those whose remote-tracking refs differ, and
  takes its lease from the reported tip. Configured fetch refspecs no longer
  affect push. When the remote has deleted the branch, a stale local
  `origin/<branch>` no longer causes a lease failure with `(stale info)` and
  a report that someone pushed mid-run. Push creates the branch and reports
  `pushed feat → origin · created origin/feat at <sha>`.

- **`ccx vcs stack restack` fetches only the refs it reads.**
  On the git lane, restack ran a bare `git fetch <remote>`, which aborted with
  `couldn't find remote ref refs/heads/<x>` when a configured fetch refspec
  named a deleted branch. Restack now asks `git ls-remote` for trunk, the open
  PR's base and the branch named by `--parent`, then fetches only those whose
  remote-tracking refs differ. When `origin/HEAD` is unset, it asks the
  remote's `HEAD` and leaves `origin/HEAD` unwritten. A branch among them that
  the remote no longer holds is refused as `restack: origin has no branch
  <name>` instead of read from a stale remote-tracking ref. Restack's helper
  errors use `restack:` in place of `push:` or `stack rebase:`.

- **`ccx vcs ship` fetches only its branch and trunk and bases new PRs on
  the remote's heads.** On the plain-git lane, a bare `git fetch <remote>`
  aborted with `ship: git fetch origin: git: exit status 128: fatal: couldn't
  find remote ref refs/heads/gone` when a configured fetch refspec named a
  deleted branch. Ship now asks `git ls-remote` for its branch and trunk,
  then fetches only those whose remote-tracking refs differ. A stale
  tracking ref for a deleted branch no longer becomes a rebase target.
  Without `--parent`, a new PR uses the nearest ancestor named by a remote
  head whose commit the remote trunk lacks, or trunk when none qualifies.
  A parent pushed from another clone counts without a local tracking ref;
  a deleted parent does not. Selecting the base reads the remote trunk first,
  so an `--amend` ship, which skips the push's fetch, no longer bases a PR on
  a parent trunk already carries. A branch whose `branch.<name>.remote` is
  `.`, tracking a local branch, now ships, pushes, and restacks against
  `origin` instead of failing on the refspec `refs/remotes/./<branch>`.

- **Worktree cleanup skips an exited pid the kernel refused to identify.**
  `ccx vcs worktree rm` refused with
  `native: identify pid 89224: operation not permitted` even though that pid
  had already exited; an immediate retry succeeded. The macOS guard already
  skipped `ESRCH` but refused on any other identification error. It now
  re-checks whether the pid has exited and skips it when the kernel reports
  `ESRCH`, a zombie, or a process in exit. A live pid the kernel still refuses
  to identify keeps refusing cleanup with the same error.

- **A push records its head in the shared pull request cache.** `ccx vcs
  ship`, `stack submit`, and `stack continue` record each pushed head
  against its pull request number as soon as the Graphite submit returns,
  and lease the pull request so the next poll reads it. The record's
  `pushedHead` sits beside GitHub's `headRefOid`, which keeps describing the
  head GitHub shows and the checks that ran on it, until GitHub reports the
  push or ten minutes pass. GitHub's REST view of #28635 trailed a
  `stack continue` push by more than four minutes on 2026-10-01.

- **A publish re-reads a pull request GitHub still shows at its old head.**
  After `ccx vcs stack submit`, `stack continue`, or a `ccx vcs ship` that
  publishes a stack run pushes, the verdict re-reads every open pull request
  whose head GitHub still reports as the one before the push, every five
  seconds for up to thirty. A head that never catches up is labelled
  `stale read: GitHub still shows <old> 30s after the push of <new> — re-run
  ccx vcs stack submit if it stays`.

- **`ccx vcs stack regenerate` owns every file below a declared directory.**
  A `[[generated]]` path naming a directory, such as Forge-AI/monorepo's
  `infra/ci/src/generated/row-graph`, now owns the files nested under it
  (`row-graph/accounts/*.generated.json`). Before, a conflict in one of them
  was refused as an unresolved file no generator owns.

- **`ccx vcs stack list`, `status`, `submit`, and `drop` name the repair for a
  branch Graphite does not track.** Instead of `gt state has no parent for
  <branch>`, the refusal reads `<branch> is not tracked by Graphite, so it
  sits on no stack — adopt it with gt track <branch> --parent <parent> (its
  nearest tracked ancestor), then rerun`.

- **`ccx vcs ship` reports a pull request create GitHub refused after the
  push.** Creating `yasyf/cc-remote`'s first pull request failed with
  `ship: gh api create pull: gh: exit status 1: unexpected end of JSON input`.
  GitHub answered with an error status and an empty JSON body, and `gh`
  reports that body only as a parse failure. The error didn't say the push had
  landed or how to finish, so the lane fell back to a raw `gh pr create`. Ship
  now runs the create under `GH_DEBUG=api` and names the logged status, as in
  `unexpected end of JSON input (HTTP 502 Bad Gateway)`. When the branch has
  an open pull request after a refused create, ship reports it as opened.
  Otherwise, the error says the push already happened and names the `gh api -X
  POST` command that opens the pull request.

- **`ccx vcs ship` posts a pull request create once more after a server
  error.** After #202, ship still stopped after one post when the branch had
  no open pull request. It now posts again when GitHub refuses with a 5xx
  status and the lookup succeeds and finds none. A pull request GitHub
  opened anyway is reported without another post; GitHub refuses a second
  open pull request for one head and base. Ship makes at most two creates,
  then names the `gh api -X POST` command that finishes the create if neither
  opens one. A 4xx refusal, a request with no response, or a failed lookup
  does not trigger another create.

- **Worktree cleanup no longer counts the Watchman server as a client of
  itself.** The watcher census exempted only its own `debug-status`
  connection, so the server's loopback connection, which places no
  subscription, read as an "unaccounted watchman client pid 1417
  (/opt/homebrew/bin/watchman --foreground …) connected with no subscription
  placing it" and refused `ccx vcs worktree rm` of a landed worktree. The
  census now reads the server's pid from `get-pid` and marks that
  connection `server`; every other unplaced client still refuses.

- **`ccx vcs stack abort` drops a run whose conflict workspace an older ccx
  opened.** A run stopped before 0.66.1 saved no registration for its
  workspace, so abort and continue refused with "was opened by an older ccx
  that saved no registration for it … remove it yourself with ccx vcs
  worktree rm --path <ws>, then run ccx vcs stack abort", and a worker
  upgraded mid-run fell back to raw pushes. Abort now recovers the
  registration from the worktree git registers at the path, when its admin
  directory is this repository's and named for the workspace and its HEAD is
  detached, and removes it with the run; continue and regenerate name abort
  as the one step. A worktree at the path that fails that test is still left
  alone, with the manual removal named.

- **Worktree cleanup skips an approved Apple service's descriptor whose
  inode the kernel refuses to resolve.** The guard discounted a descriptor
  only when the kernel refused to describe it at all; one it described by a
  path that could not be proven, and then refused to resolve by inode with
  EPERM or EACCES, failed every cleanup. On macOS, `knowledge-agent` and
  `ContextStoreAgent` hold streams under the SIP-restricted
  `/private/var/db/biome` on the same volume as `~/.claude`, so
  `ccx vcs worktree rm`, `--dry-run` included, refused every worktree with
  "could not verify that … is idle: … resolve inode … which the kernel path …
  does not name: permission denied". That refusal now takes the same
  approved-service path as a withheld descriptor, verified before and after
  the pass, and `/usr/libexec/knowledge-agent` and
  `CoreDuetContext.framework/Versions/A/Resources/ContextStoreAgent` join the
  approved services. A descriptor of any other process that the kernel will
  not place still refuses cleanup with the same message.

- **Worktree cleanup accepts a worktree whose submodules are not checked
  out.** Cleanup refused any worktree whose index held a submodule entry,
  but git refuses to move a worktree only when one of those submodules is
  checked out. In Forge-AI/monorepo, whose index carries
  `fde-docs/vendor/book-of-iris`, `ccx vcs worktree rm` refused clean
  worktrees, and `ccx vcs stack continue` and `abort` refused to close their
  sparse conflict workspaces, which left the run stuck. Cleanup now refuses
  only a submodule with a `.git` at its path, and names that path.

- **`ccx vcs stack rebase` moves branches that other clean worktrees hold.**
  After publishing, a branch checked out in another worktree kept its old
  commit, and every branch above it stayed too. In Forge-AI/monorepo, where
  `ccx vcs stack new` gives each branch its own worktree, a rebase from the tip
  published all six b2-net branches and moved none of them. Such a branch now
  moves onto its published head, and its worktree is updated with it, when that
  worktree is clean and the head carries the same commits; a worktree with
  uncommitted work keeps its branch and names why.

- **`ccx vcs prune` works from a detached HEAD.** It read merged branches from
  `git branch --merged`, which lists a detached HEAD as `(HEAD detached at
  origin/dev)`, and passed that label to `git branch -d`. Merged branches now
  come from `refs/heads/` alone.

- **`ccx vcs stack submit` reopens a pull request its landed parent's deletion
  closed.** When a parent landed and its branch was deleted before the child
  was resubmitted, GitHub closed the child's pull request. `stack submit`
  refused it and pointed at `ccx vcs stack drop --repair`, which refused in
  turn because the landed parent was gone from the remote and pointed back at
  `stack submit`. In Forge-AI/monorepo, #28192 sat in that loop. A stack
  rebase or submit now puts the deleted base back, reopens the pull request,
  retargets it onto the branch's new parent, deletes the base again, and only
  then pushes, since GitHub will not reopen a pull request whose head was
  force-pushed after it closed. A new parent the remote does not carry yet is
  refused with the command that publishes it.

- **`ccx vcs stack rebase` and `stack restack` stay in this lane.** A run
  planned every branch stacked on the bottom of each branch it named, so a
  `--parent` onto another lane's branch, or a lane cut from a shared ancestor,
  pulled every sibling lane into the plan. In Forge-AI/monorepo, a
  `--parent` onto one lane's branch planned to move five other lanes. A run
  now plans the branch checked out here, the branches below it down to trunk,
  and those stacked above it, plus the same for each branch `--parent`,
  `--linearize`, or `--landed` names. `--all-lanes` widens it to every branch
  gt tracks.

- **A pull request closed mid-stack is dropped, not refused.**
  `ccx vcs stack submit`, `stack rebase`, and `stack restack` refused a stack
  holding a branch whose pull request was closed without landing. When that
  branch's commits conflicted with trunk, `ccx vcs stack drop` failed too. The
  run now drops the branch the way it drops a landed one. Its children replay
  onto its parent without its commits, the plan names it as
  `drop (#N closed)`, and the local branch stays. A pull request GitHub closed
  because its base branch was deleted still carries live work, so the run
  refuses it and points at `ccx vcs stack drop --repair`.

- **A parent whose pull request lands mid-run is dropped, not pushed.**
  Before it pushes, `ccx vcs stack continue` checks the stack's pull requests
  again. If one landed while the run was stopped, its branch is never pushed
  back. The run is replanned with that branch landed, so its children are
  replayed onto trunk without its commits. A landed branch whose local head
  is a replay of the landed head is also recognized as landed, where before
  it was refused as holding commits past the landing.

- **`ccx vcs stack drop` replays a branch that still carries the dropped
  commits.** gt can record a branch's parent revision below the dropped
  branch's head, for example after `gt track --parent` reparented it past the
  dropped branch. That branch is replayed from the dropped branch's head.
  Before, the drop refused with a `gt restack --only --branch` remedy that
  gt treated as a no-op.

- **A stack rebase no longer regenerates a generated file the replayed
  commit deletes.** A conflicted listed file the replayed commit deletes
  stays deleted, and so does one the human resolved with `git rm` before
  `ccx vcs stack continue`. Neither runs its generator. The `[[generated]]`
  declaration is read from the conflict workspace's index instead of the
  rebase's `HEAD`, so a commit that removes or changes an entry takes effect
  at its own stop. When a generator also owns a kept file, the deletion is
  staged after that generator runs so it cannot restore the deleted file.

- **`ccx vcs stack rebase` batches pull request reads over GraphQL.**
  `stack submit`, `stack restack`, `stack continue`, and
  `ccx vcs ship --tip-only` use the same read on the Graphite lane. On
  2026-09-30, parallel lanes in Forge-AI/monorepo exhausted their shared
  token's REST budget. `ship --tip-only` and `stack rebase` failed with
  `API rate limit exceeded for user ID 709645` (HTTP `403`), while GraphQL
  had 4999/5000 points left.

  Queries of up to 40 branches now replace the REST reads per branch,
  keeping large `--all-lanes` reads within the GitHub limit of 500,000 nodes
  and its request timeout. A GraphQL rate-limit refusal or unavailable
  repository metadata sends the read to the previous REST
  path; `gh` fills `{owner}/{repo}` from the checkout. Other GraphQL
  failures stop the run.

  The query takes the newest PR from this repository among the 10 newest
  per head name. If forks fill those 10 slots and `totalCount` shows more
  PRs exist, only that branch is read
  over REST with its owner-qualified filter. Landing checks are unchanged.

- **`ccx vcs stack rebase` runs on separate stacks no longer block each
  other.** Each run keeps its state under its stack's root branch, so lanes
  rebase different stacks side by side. `continue` and `abort` act on the
  run for the branch or conflict workspace they are run from. A second
  rebase of a stack already in progress is refused with the holder's pid,
  host, and age. A run whose process died before it applied anything, with
  no conflict workspace waiting, is reclaimed after five minutes.
  `continue --stack <bottom branch>` and `abort --stack <bottom branch>`
  name a run from any working copy, and `abort` clears a run whose conflict
  workspace is already gone.
- **`ccx vcs stack submit` and `ccx vcs ship` push over a replay of their
  own last submission.** A remote head whose commits above trunk carry the
  same ordered patches as the head gt last submitted, such as a graphite-app
  restack, is leased on and replaced instead of refused as diverged. A remote
  holding a merge, or a patch this repository never submitted, is still
  refused.

- **A stack rebase never takes over a run another process still drives.**
  A rebase, `continue`, or `abort` refuses a run that another live process
  still drives, matched by pid and process start time. A rebase checks this
  before planning when its branch belongs to such a run. A run is marked
  applied before its branch refs are written, so a crash in between leaves
  a run that `continue` finishes.

- **A stack that `stack rebase --no-push` or a printed `gt restack` step
  rewrote can be pushed again.** The divergence check accepts a remote head
  equal to the branch's last submitted head and pushes under a lease on it.
  A remote that a foreign push moved is still refused.

- **`ccx vcs ship` and `ccx vcs stack submit` leave a frozen parent alone.**
  A branch gt holds (`gt freeze`, or a merge in progress) is no longer a
  refusal: it keeps its head, is not pushed, and its children restack onto
  that head and open their pull requests against it.

- **A stack rebase refusal names how to resume or drop a saved run.**
  When a branch to move was checked out or dirty in another working copy,
  the refusal said `no branches moved — ... retry with ccx` even though the
  run's state was already saved. Retrying then hit `already in progress`.
  A refusal inside a saved run now names `ccx vcs stack continue` to resume
  or `ccx vcs stack abort` to drop it. Only refusals before a run exists say
  to retry.

### Upgrade

- A stack rebase started by 0.65.x keeps its state in
  `.git/ccx-stack-rebase/state.json`. This release refuses to run beside
  that file and names the `rm -r` to run once the old run is finished or
  aborted with the old binary. When its last run clears, this release also
  removes `.git/ccx-stack-rebase/`, which 0.65.x reads as a held lock.

## [0.65.1] - 2026-09-25

### Fixed

- **Graphite stacks stay whole after a branch is rebased outside
  `gt`.** Branches marked `BAD_PARENT_REVISION` or `INVALID_PARENT` remain in
  the stack and need a restack. When the recorded parent revision is no
  longer in a branch's history, restack replays its commits from the
  merge-base with its parent and clears the stale validation result.

- **Restacking with `ccx vcs stack restack` avoids Graphite timeouts in
  repositories with many tracked branches.** It asks Graphite about only
  the current branch and its ancestors, then fetches trunk from trunk's own
  remote and replays the stack without `gt sync`. When a parent merged at its
  current local head, its surviving children move to the first ancestor
  that has not landed. Parents with local commits beyond the merged head
  keep their children.

- **An orphaned plugin cache no longer shadows a newer `ccx`
  install.** If a cache directory is marked `.orphaned_at` and has a newer
  live sibling version, its launcher runs the newest live sibling's
  `bin/ccx` with the original arguments. Existing sessions with an old
  plugin directory on `PATH` pick up the newer install.

## [0.65.0] - 2026-09-25

### Added

- **`ccx vcs stack rebase` replays a whole Graphite stack from recorded
  bases.** It records every branch's local and remote head before rewriting
  the stack, then computes each new head without checking out the branch.
  A push can no longer change the old base a child replays from, and a branch
  held by another working copy can move too. Branches whose pull requests
  landed drop out of the stack, with their children replayed onto the first
  surviving ancestor so a squashed parent's commits stay behind. `--dry-run`
  prints the plan; `--parent <branch>=<parent>`, `--linearize a,b,c`, and
  `--landed <branch>` override its parents, branch order, and landed branches.

- **A stack rebase conflict opens a workspace with the rebase in progress
  and leaves the stack's refs unmoved.** The detached workspace lives at
  `~/.claude/worktrees/<repo>/conflict-<branch>`, with `rerere` and
  `rebase.updateRefs` off so saved resolutions cannot silently settle the
  conflict or move another branch. A brief names the conflicted files, both
  pull requests' intent when the parent has one, and the upstream commits
  touching those files. Resolve and stage the files there, then run
  `ccx vcs stack continue` from any working copy to finish the stack.
  `ccx vcs stack abort` discards the stopped run and its conflict workspace.

- **A completed stack rebase writes the branch refs in one transaction
  and pushes under the remote heads recorded at the start.** The transaction
  refuses if a surviving branch moved locally during the run. It then records
  `gt`'s parents and force-pushes with an explicit lease per branch, so a
  concurrent remote push cannot be overwritten. One verdict line per pull
  request names its head, parent, and mergeability. The command never changes
  labels, and `--no-push` keeps the rewritten stack and `gt` record local.

### Changed

- **`ccx vcs stack rebase` is a separate command that pushes by default.**
  It was an alias of `ccx vcs stack restack`; scripts using that name now run
  the new Graphite stack rebase. Use `ccx vcs stack restack` for the former
  behavior, or pass `--no-push` to the new command to keep its rewrite local.

## [0.64.2] - 2026-09-25

### Changed

- **`ccx vcs ship --dry-run` finds a tracked parent without checking every
  tracked branch for containment.** One `git for-each-ref --merged` lists
  the branches the current branch contains, and only the tracked candidates
  need ancestry comparisons. A repository with many unrelated tracked
  branches no longer pays for a subprocess per branch to plan adoption.

### Fixed

- **`ccx vcs ship` updates pull request titles and bodies through REST.**
  The update used `gh pr edit`, spending the GraphQL budget after the push
  had already succeeded. These edits now use the GitHub REST endpoint. If an
  update fails, the error says the push already happened and gives quoted
  commands to retry only the remaining pull request edits; a body read from
  stdin is requested again instead of pointing at a deleted temporary file.

- **`ccx vcs stack drop` reads and retargets pull requests through REST.**
  Its branch lookup, verification, base changes, and reopen step now use
  `gh api`, so those steps no longer spend the GraphQL budget. Recovery
  commands use the same routes and quote branch names for the shell.

- **`ccx vcs prune` recognizes squash landings on the Graphite lane.**
  Git ancestry cannot see a squash, so these branches survived a prune even
  after their pull requests landed. A branch now qualifies when Graphite
  reports the pull request merged at exactly its local head. Branches with
  later commits or held by a working copy stay put; deletion checks the
  recorded heads again and reparents the surviving Graphite rows.

## [0.64.1] - 2026-09-24

### Fixed

- **`ccx vcs pr status` passes its context to the working-directory lookup.**
  The new command still called `workingDir` without an argument after the
  helper gained a required context, leaving 0.64.0 unable to compile. Passing
  the command's context fixes that call and lets repository discovery use
  the directory the context carries.

## [0.64.0] - 2026-09-24

### Added

- **`ccx vcs pr status <n>` reports a pull request's Graphite queue state
  by number.** It reads Graphite's own record and answers `queued`,
  `not queued`, or `landed`, including pull requests queued from the web UI
  without a merge label. A landed verdict requires the recorded squash
  commit to be reachable from the base branch on GitHub; a queued verdict
  names the commit the queue admitted. Several numbers can share one call,
  `--repo owner/name` selects the repository, and `--json` emits the report
  for scripts.

### Changed

- **Child commands use the environment carried by their context.** A caller
  can supply environment variables for its children without changing the
  process environment, and a single command's overrides still take
  precedence. Executables resolve against that child's `PATH` before the
  selected Git directory moves to the front of the inherited search path,
  so a `gh` or `gt` beside Git cannot displace the one the caller selected.

## [0.63.0] - 2026-09-24

### Added

- **An unscoped `ccx vcs ship` names the paths it swept into the commit.** With
  no paths on the command line, ship stages `git add -A`. Git stages from the
  repository root, not the working directory, so in a checkout several sessions
  share the commit carries whatever anyone else left dirty, and reads exactly
  like one that did not. The summary now leads with `swept N path(s): a, b, c`,
  capped at five names with a count for the rest. The list comes from `git add
  --verbose` instead of a second `git status`, so the ship still makes one
  subprocess where it made one before, and a scoped ship reports nothing, its
  paths being arguments already. This reports a sweep; it does not refuse one.

### Changed

- **CI restores the embedded WebAssembly artifacts from a shared cache,
  cutting a measured full run from about 28 minutes to 16.3.** Five jobs
  rebuilt the format-core engine, model2vec embedding engine, and tree-sitter
  grammars independently, spending 1,508 seconds on redundant work per run;
  four places in `ci.yml` repeated the toolchain setup and build block. One
  composite action, `.github/actions/wasm`, now caches all three through
  `actions/cache`, keyed on a hash of the build scripts and every source
  input, and installs Rust and Zig only on a miss. A cache hit takes
  2 seconds against 276 rebuilding; the `lint` job fell from 5.2 minutes to
  61 seconds. The skip reads `steps.<id>.outputs.cache-hit`: a restore
  preserves the artifacts' archived mtimes while checkout gives the sources
  newer ones, so the build scripts' own staleness checks rebuild a valid
  cache. `release.yml` still builds the artifacts in its own `pre-build` on
  the `goreleaser` host.

- **`internal/vcstest` copies a template per test instead of initializing
  hundreds of repositories from scratch.** Trunk name, `jj`/`gt` ownership,
  and presence of an origin key a template built once per process; branch,
  worktree, conflict, detached-head, dirty, staged, and index-lock variants
  still run on each copy. Construction fell from 1.49 seconds to 36 ms for
  `gt` with a remote and from 1.03 seconds to about 30 ms for `jj` with one.
  `internal/cli` fell from 971 to 719 seconds locally and from 574 to
  413 seconds on CI's Ubuntu runner with `-race`. Only the `gt` shim keeps
  the 300 ms teardown wait: its detached cache refresher outlives the command
  and keeps writing under its `HOME` and into the argv log. Copying also
  exposed Git's detached `maintenance run --auto`, which holds
  `objects/maintenance.lock`; the template sets `maintenance.auto=false` and
  `gc.auto=0` in both the working copy and bare remote to stop that writer.
  The origin starts as a relative path so the pair survives copying, then
  becomes the copy's own absolute path. Git resolves a relative remote URL
  against the process working directory, so a command in a linked worktree
  otherwise misses its origin.

### Fixed

- **`ccx vcs stack drop` now points to `ccx vcs worktree rm` when another
  working copy holds the branch.** The refusal named `remove`, a verb that
  never existed: `internal/cli/worktree.go` registered `rm` when the command
  was created, seven weeks before the message was written. The regression
  test `TestSuggestedCommandsAreRegistered` parses every non-test Go file,
  extracts `ccx ...` invocations from string literals, and walks each down a
  real root command tree. A walk that stops at a parent with subcommands
  names a verb that parent doesn't have. The test caught the bad suggestion
  on the unfixed tree and scans 52 invocations.

- **`ccx vcs ship --no-commit` proceeds over untracked scratch.** The mode
  pushes a commit already in place, so it refused any dirty working copy to
  keep uncommitted work from being left out of the branch and pull request the
  same run updates. It counted git's untracked paths as dirty, so a build
  artifact or a `.worktrees/` directory refused the ship outright, though a run
  that cuts no commit could only have left that scratch behind anyway. It now
  refuses on changes to tracked files only and reports what it left as `left
  untracked: <paths>`, capped at three names with a count for the rest. Under
  jj there is nothing to exempt, a new file being part of the working-copy
  commit `--no-commit` pushes.

## [0.62.0] - 2026-09-23

### Added

- **`ccx vcs stack drop <branch>` removes a branch from a Graphite stack
  without closing the pull requests above it.** GitHub closes a pull request
  associated with a deleted branch, and its automatic retargeting only fires
  once that branch's own PR has merged — closing it first doesn't qualify.
  Drop reads the parent and children from gt's metadata, retargets every open
  child PR onto the parent, and reads them back to confirm each stayed open
  before it reparents gt's rows, replays the children, and deletes the local
  and remote refs last. It refuses before mutating outside the Graphite lane,
  on trunk, on an untracked branch, or when another working copy holds the
  branch. `--repair` recovers a retarget that didn't take: it finds PRs whose
  base ref is missing, puts a dead ref back at the local head of the branch
  they're moving onto, reopens and retargets them, and deletes the
  resurrected ref only once every PR sharing it reads back open.

### Fixed

- **`task lint` is pinned to golangci-lint 2.13.2 in `mise.toml`, resolved by
  both the local gate and CI.** Neither lane pinned a version — the Taskfile
  ran whatever `golangci-lint` PATH resolved to, and CI installed `latest` —
  so 2.13.1 landing invented 48 findings (45 `prealloc`, 3 `gosec`) on an
  untouched tree while CI, already on 2.13.2, stayed green. A local gate that
  can never run clean gets ignored wholesale, which is how a lane running
  `task lint` saw 49 findings and missed the one that mattered. `task lint`
  and `task fmt` now run through `mise exec`, and CI reads the same pin out
  of `mise.toml` instead of installing `latest`.

## [0.61.0] - 2026-09-21

### Added

- **`ccx vcs ship --dry-run` reports what a ship would do and does none of it.**
  The plan names the commit, the push target, the rebase a moved remote would
  force, and the pull request the run would open or update. It reports the
  refusals a real run would earn too, rather than only the work: a dry run that
  reads clean over a ship that would refuse is worse than no dry run.

- **`ccx vcs worktree park` frees the ref a checkout pins.** A branch checked
  out in another working copy cannot be moved, which is what a restack reaching
  across worktrees runs into. Parking detaches that checkout so the ref is free,
  and `ccx vcs status` now carries a trunk line reporting a local trunk that has
  drifted from the remote instead of leaving it to be discovered by a failed
  rebase.

- **`ccx vcs status` lists the code-scanning alerts open on a head.** Alerts sit
  on a different resource from checks, so a CodeQL check run can report success
  or skipped while alerts stand open against the same commit. Status splits them
  by whether the diff touches the file, and only the answerable half becomes a
  blocker. A repository that has never analysed answers 404 and has nothing to
  report; a viewer without the scope is reported as unreadable rather than as a
  clean head.

### Changed

- **`ccx vcs status` reads the checks, not the rollup over them.** A neutral run
  that holds the merge, a required check that skipped, a required check that
  never reported, and a cancelled build with no failing check under it are each
  now a blocker naming what happened. Required checks were the load-bearing bug:
  `statusRequired` read only `branchProtectionRules`, and a base branch governed
  by a repository ruleset reports an empty required list there — indistinguishable
  from a base that requires nothing, so no check was ever marked required. Base
  branch rules now come back on `baseRef` in the same batched round trip, unioned
  with the protection rules. Status also learns what a base branch normally
  grades, from the checks the last five pull requests merged into it carried, and
  names what is absent on the head.

### Fixed

- **`ccx vcs ship` holds the work a rebase moves as a commit, not on the shared
  stash.** `refs/stash` is shared by every working copy of a repository, so
  `git rebase --autostash` builds one stack whose order says nothing about which
  entry belongs to whom. What the rebase moves is never the ship's own work — a
  scoped ship leaves every excluded hunk in the tree by construction — so in a
  shared checkout it is another lane's. Ship now holds it as a commit of its own,
  on the failure path too, and a restore that will not go back is a refusal naming
  the commit and the files in it. It no longer advises `git stash pop`, which
  takes whatever sits on top of the shared stack; `git stash apply <sha>` against
  the named commit is the recovery.

- **A stack submit refuses a branch proposing commits the remote trunk already
  holds.** A copy made by a replay off a drifted base has a sha of its own and
  ancestry cannot see where it came from, which is how a one-file change opens a
  pull request showing a hundred. Patch identity can: the submit asks `git cherry`
  per branch, bounded by that branch's planned base, and refuses before the push.
  A restack now pins every lane to the remote trunk, unwinds a chain that stops
  partway rather than leaving two bases in one stack, and refuses a pass that left
  a branch behind trunk instead of reporting success over it.

- **A repo Graphite cannot submit to is reported as a decline, not an `ERROR`.**
  Ship never attempted the gt lane there — the cached reachability verdict demotes
  before anything mutates — so quoting gt's `ERROR:` banner reported a designed
  lane as a failure. The note now names the repository and carries the remedy.

- **An MCP `ccx_code_grep` with a `globs` filter no longer returns a false zero
  in a worktree.** A repo-scoped call passed the repository as a path operand
  rather than running in it, so the glob matched nothing and the search reported
  no matches over files that contain them.

- **The grep fallback's include globs no longer lose to its hidden-path
  excludes.** Both greps read `--include` and `--exclude` as one ordered list
  where the last matching rule decides, and the engine emitted the excludes
  first — so with `--glob '*.go'`, GNU grep 3.11 returned the non-matching files
  the glob excluded and BSD grep returned the hidden files the excludes skip.
  The includes now precede the excludes. Caught by the live engine-agreement
  test the moment CI started installing ripgrep to compare against.

## [0.60.0] - 2026-09-21

### Added

- **A grep naming explicit source files rewrites to `ccx code grep`.** A search
  already bounded by its own operands stayed on the raw engine, so
  `grep -n <pattern> api/src/Team.ts` returned whole matching lines with no
  anchors to chain from. It now becomes
  `ccx code grep <pattern> --glob api/src/Team.ts` across 46 source suffixes,
  with several operands mapping to the `-- <f1> <f2>` form. The bounded lane
  never blocks: an unmappable shape runs raw, since a search its own operands
  already bound has nothing to steer away from.

- **Bare `gt restack` rewrites to `ccx vcs stack restack`.** The ccx form is a
  correctness superset — it runs `gt sync --no-interactive` and then restacks
  the branches gt declined, reaching a stack whose branches sit in different
  working copies by driving gt from each of them. Only the bare form maps:
  every `gt restack` flag scopes the restack, and ccx takes no scoping flag.
  `gt sync` is deliberately not rewritten, because substituting the command
  that contains it would move branches the caller never asked to move.

## [0.59.1] - 2026-09-20

### Fixed

- **Executable paths and quotes no longer bypass Captain Hook guards.** Guard
  matching now uses each command's normalized name, so spellings such as
  `/usr/bin/grep`, `"grep"`, `/opt/homebrew/bin/rg`, and `/bin/cat` reach the
  same transcript, dependency, recursive-search, and manifest policies as the
  bare command names.

- **Recursive grep searches rewrite before downstream pipeline filters.** A
  tree search that feeds `grep -v`, `head`, `sort`, or another consumer now
  becomes a bounded `ccx code grep`; only a grep that consumes pipe input stays
  raw. The tautological GNU grep filter `--include=*` is also omitted from the
  rewrite instead of becoming ripgrep's positive `--glob '*'`, which re-enabled
  ignored dependency trees such as `node_modules`.

## [0.59.0] - 2026-09-17

### Changed

- **`repo find` bounds the walk behind its ignore disclosure.** The footer
  naming how many ignored files a glob also matched came from a second walk of
  the whole tree with the ignore chain switched off. On a monorepo carrying
  nested checkouts and `node_modules`, that one number cost 67-73 s of CPU,
  56 s of it in the kernel. The walk now stops after 50,000 files, and the line
  reports a floor — `3+ ignored files hidden (scan capped)` — rather than a
  total. Where the budget buys no match at all, it says the scan stopped at its
  cap instead of printing a bare `0`. The same listing costs about 3 s of CPU,
  and the rows it prints are unchanged.

### Fixed

- **A warm semantic index no longer rewrites its whole cache.** `index.Load`
  stored unconditionally. A fully warm hit re-marshalled the chunk corpus and
  the vector matrix and reinstalled them — 295 MB on a large monorepo — to
  write bytes identical to the ones already on disk. It now stores only when
  the build differs from the manifest it read.

- **A cold index build no longer peaks at nine gigabytes.** Chunking fanned out
  to `runtime.NumCPU()` workers, each instantiating its own tree-sitter WASM
  module. The embedding pass downstream serializes on one shared instance, so
  that width bought nothing while the peak scaled with the core count. The
  fan-out is now capped at eight. The vector matrix loads into a single backing
  array rather than one allocation per row, the previous index is released
  before the embedding pass, and a finished build hands its transient pages
  back to the OS. Peak resident memory for a 143,828-chunk index falls from
  9.31 GB to 1.97 GB, and a resident MCP server holding that index from
  1244 MB to 1146 MB.

## [0.58.2] - 2026-09-15

### Fixed

- **Read a Graphite queue landing from the trunk, not the closing account.**
  The queue squash-merges a stack into one trunk commit and closes every pull
  request in it, so a landed one reads `CLOSED` with a null `mergedAt`. It
  closes the pull requests it drops the same way, along with the children whose
  base branch an unlanded parent deleted and its own `[Graphite MQ]` draft pull
  requests, and `vcs status`, `vcs info --json` and `vcs reviews` reported all
  of those as merged. That close is now a question rather than a verdict,
  answered by the squash whose subject ends `(#<n>)` on the base branch or by
  Graphite's own "Merged by the Graphite merge queue" line. Neither present
  means genuinely closed. Each command reads evidence it has already fetched,
  so the common path costs no extra request, and evidence that cannot be
  fetched reads as not landed.

## [0.58.1] - 2026-09-15

### Fixed

- **Fix hook failures caused by conflicting binrun versions.** The shim now
  pins binrun v0.6.1 and installs it at `~/.daemonkit/binrun/<tag>/binrun`,
  so plugins pinning different tags no longer replace each other's runner. It
  checks `BINRUN_BIN`, the per-tag runner, then `binrun` on PATH before a
  one-time download verified with SHA-256. The shim no longer reads or writes
  `~/.daemonkit/bin/binrun`. Plugin binary behavior is unchanged.

## [0.58.0] - 2026-09-09

### Changed
- **ccx runs the git that PATH names, stepping past Apple's stub.** On macOS
  `/usr/bin/git` is a stub that spawns and then execs the real git inside
  `Xcode.app`, and an endpoint-security agent scans every exec off the sealed
  system volume, so the stub pays that scan twice. Measured on a developer
  laptop, `/usr/bin/git --version` takes 0.52s against 0.01s for Homebrew's git,
  and 5.09s cold. `/usr/bin` precedes `/opt/homebrew/bin` on a default PATH, so
  every one of ccx's roughly 16 git calls per ship paid it, as did the 20 more
  that gt spawns.

  `exec.LookPath`'s answer is now returned untouched unless it lands in
  `/usr/bin` or `/bin`. Only then does ccx walk PATH past those directories for
  the first executable `git`. The rule names the stub directories to step past
  rather than an allowlist of good ones, so on Linux and on an Intel mac nothing
  changes and no extra work happens. `CCX_GIT` names a git outright and skips
  the search. Child processes inherit a PATH led by the resolved git's
  directory, which is what lets gt's own git spawns benefit; that directory
  already sits on PATH, so nothing new becomes reachable and only git's
  resolution order changes.

  Medians of five runs on a three-branch stack: `ccx vcs diff` 1.98s to 0.30s,
  `ccx vcs info` 4.17s to 0.96s, `ccx vcs stack list` 2.67s to 0.31s. A shim
  named `git` placed first on PATH recorded 22 invocations from one `gt modify`,
  which is why `gt modify` drops from 17.8s to 6.4s.

  ccx no longer checks the version of the git it picks. A git older than 2.44
  sitting ahead of `/usr/bin` will fail `gt restack`, which needs
  `git replay --onto`; the error names the missing subcommand, and `CCX_GIT`
  overrides the choice. An earlier draft probed `git --version` to refuse such a
  candidate, but the probe ran on the exec path under a context detached from
  the caller's, breaking the timeout every `RunCLI` promises, and a probe that
  timed out was remembered — so one contended probe at startup pinned the
  process to the stub for its lifetime, silently, exactly when the machine was
  busiest.

- **The graphite lane places its commit with git, not by running `gt modify`.**
  That subprocess was 67s of a profiled 104s ship: one Node boot and about 20
  serial git children to produce one `git commit --amend`. ccx had already
  replaced the other two gt processes on the hot path, reading graphite's
  SQLite directly instead of running `gt state` and submitting through the
  graphite API instead of `gt submit`.

  Both forms of `gt modify`, the amend and the `-c` append, are now a
  `git commit` of the index followed by the restack ccx already performs with
  `git replay` and the `parent_branch_revision` write it already makes. The
  hunk-scoped path, which commits a selection through a throwaway
  `GIT_INDEX_FILE`, is covered too. On the real cc-context repository the commit
  phase with no upstack is three git spawns and 2.3s.

  `gt create` still runs gt. The two verbs differ in what they owe graphite's
  database: a modify changes no branch's parent and creates no row, so its whole
  metadata delta is the column ccx already writes, while a create needs a row
  that does not exist yet and ccx has no insert path for one. `branch_revision`
  and `parent_head_revision` are left as the existing restack path leaves them.
  Graphite populates both but reads neither when deciding a restack — it derives
  that from `parent_branch_revision` against the parent's live head — and
  rewrites both on every invocation; setting them stale by hand on a real stack
  left `gt state` and `gt log short` correct.

  An upstack that will not replay reports the branch, the working copy holding
  it, and the `gt restack --only --branch <b>` that resolves it, because the
  commit has landed by then and a bare conflict would strand the caller.

- **A ship reads graphite's tracked state once, not once per caller.** An
  ordinary ship read gt's database and enumerated refs twice; an untracked
  branch needing a restack with `--reviews` did it six times. One per-run memo
  now holds both the git common dir and the state, dropped after the commit,
  after a restack, and after a `gt track` — the three steps that move a head or
  write a row. It resolves the common dir on the first read that needs one, so a
  run that never reads gt's metadata does not pay the lookup. `gtmeta` also asks
  `git for-each-ref --stdin` for the refs its rows name, rather than listing
  every ref in the repository and discarding most of them.

- **The graphite submit stops waiting on calls that do not depend on each
  other.** `is-repo-synced` and `pull-request-info` run together, and the synced
  verdict is remembered on disk for a day beside the reachability verdict ccx
  already caches, under the same lock and schema version. Only a synced answer
  is stored: every other verdict aborts the submit, so no later run is left to
  serve a cached refusal, and remembering one would make someone who had just
  added the repository wait it out. The submit still posts one pull request per
  call, bottom-up, which is what gt does and what keeps a multi-branch submit
  from being refused.

  The pull request numbers graphite returns are also enough to skip the GitHub
  query ccx made for the same branches, on a ship that already writes every
  branch's body — the case where the bodyless-pull-request warning that query
  feeds cannot fire. Any other ship still asks.

- **The trunk fetch overlaps the staging and the commit.** It depends on nothing
  the commit produces. It starts after the preflight rather than at the top of
  the run, because the guard that refuses a landed parent reads the same ref the
  fetch moves.

## [0.57.0] - 2026-09-02

### Fixed
- **A graphite submit of more than one branch came back `400 Bad Request`
  after every branch had already been force-pushed.** 0.52.0 sent the whole
  downstack in one submit call, a `prs` array with an entry per branch. gt
  never sends more than one: its submit loop posts a single-entry array per
  branch, bottom-up, and gt 1.8.6 submitting a two-branch stack through an
  HTTPS recorder is two POSTs with one entry each. ccx's own single-entry
  create succeeded. gt then created four branches off non-trunk bases with the
  same recorded base shas ccx had sent, and succeeded four times. Both of
  ccx's batched submits were refused, five creates in one array and then an
  update and a create in one. The batched array is the one property both
  failures share and no success has. What the server said about it was never
  seen, since the failing run predates 0.54.0's body quoting. The request
  schema recovered from the gt bundle permits the array outright, so the
  handler is stricter than the contract it publishes. The pushes ran before
  the submit, so a five-branch stack ended with five pushed branches and no
  pull requests.

  Ship now submits as gt does: one branch per call, in stack order. The push
  is gt's too — one `git push --atomic` naming every ref, each under its own
  `--force-with-lease`, so every branch moves or none does. The N single-ref
  pushes it replaces each carried an `--atomic` of its own, covering exactly
  one ref, which guaranteed nothing. A refusal partway through the loop names
  the pull requests that already landed and says every branch is pushed, since
  gt's loop has no rollback and ccx does not invent one.

- **`ccx vcs ship --amend` reported success and pushed the un-amended commit
  when the amend itself failed.** Every `git commit` failure was handed to the
  empty-commit classifier, and on a branch ahead of trunk that classifier
  answers "already committed" — so an amend git had refused outright came back
  as `nothing to commit — shipping as --no-commit · already committed <sha>`,
  exit 0, with the new message never applied and the old commit pushed. The
  graphite lane already guarded this; the git lane did not. An amend failure
  never means no commit was needed, so git's own error is now reported
  instead.

### Changed
- **A path-scoped ship whose paths are already committed submits the branch
  instead of refusing.** An empty ship on a branch ahead of trunk already
  skips the commit and submits as `--no-commit`; naming a path switched that
  off — a path scopes a commit, the reasoning went, and this path cuts none.
  That reading is backwards for the case that actually happens. A scoped ship
  is what a delegate runs in a shared working copy, and finding those paths
  clean on a branch trunk sits behind means the work landed, not that there is
  nothing to do. The refusal named no way back in either, so the delegate
  half-recalled `--no-commit` and hand-rolled the pull request.

  A scoped ship now takes the same path as an unscoped one: the commit is
  skipped and the branch pushed and submitted as it stands, the report naming
  the paths — `nothing to commit in <paths> — shipping as --no-commit`. The
  refusal survives only where the branch carries nothing above trunk — true
  when it sits behind trunk as well as level with it — and it now says so
  instead of asking whether a prior ship already landed the commit. An
  explicit `--no-commit` alongside paths is still refused as the contradiction
  it is: `--no-commit takes no paths — a path scopes a commit, and --no-commit
  cuts none`.

## [0.56.0] - 2026-09-02

### Changed
- **A stack is restacked with git, not with `gt restack`.** git will not rebase
  a branch a sibling checkout has checked out, and gt answers that two ways: for
  some branches it declines them on stdout and exits 0, for others it runs the
  rebase anyway and dies on git's `fatal: '<b>' is already used by worktree`,
  exit 128. ccx's sweep was built on the first answer: drive one `gt restack` from each
  working copy holding a branch of the chain. The second answer aborted it
  mid-stack, leaving half the chain rebased onto a parent the other half no
  longer sat on.

  The restack no longer asks gt, and no longer checks a branch out. ccx already
  reads every branch's parent and the revision it was last restacked onto out of
  Graphite's own database. It walks the chain bottom-up and replays each branch
  sitting off its parent with `git replay --onto`, which computes the new
  commits and moves the refs, leaving every working tree and index untouched. A branch another checkout holds is then not a special case at all,
  and the topology that broke the sweep stops mattering. Each moved branch's
  working copy is reset onto its new head afterwards, its uncommitted work
  stashed before the ref moves and popped after — the property gt gave by
  stashing a lane it rebased in place. `parent_branch_revision`, the one column
  a restack changes, is written back so gt still reads the stack as restacked.

  A branch already on its parent is left where it is, keeping the shas its pull
  request was pushed as. Only branches gt reads as off their parent move,
  plus the branches above those. That is inherited through each branch's own
  parent: a whole-stack walk is a tree, and a stale branch in one subtree says
  nothing about a sibling in another.
  A conflict applies nothing and leaves no rebase open, so instead of `gt
  continue` the refusal names the branch, the working copy holding it, and the
  `gt restack --only --branch <b>` that resolves it interactively. The report
  reads `restacked N branches`, and `across N working copies` when more than
  one had to move.

  `ccx vcs restack` still runs `gt sync` first — that fetches trunk and prunes
  the merged branches, which is a different job — and the branches it declined
  are the ones this pass moves.

## [0.55.0] - 2026-09-01

### Fixed
- **A branch gt declined as already merged was reported as one sitting off its
  parent.** gt brackets a decline as `Did not restack branch <b> because it is
  <reason>`, and ccx cut its output on that literal — but the merged decline
  reads `because it has been merged`, so the line matched nothing, the reason
  was dropped, and the refusal degraded to `gt restack left <b> off its parent
  — see gt's output above`, pointing at output a non-streamed run never shows.
  The ship then went on to submit branches whose commits were already on trunk,
  which Graphite answers with a 400.

  The merged decline is recognized, and it no longer borrows the wording of a
  branch a restack could fix: the refusal reads `<b> is already merged, so there
  is nothing to submit — drop it with gt untrack <b>`.

## [0.54.0] - 2026-09-01

### Fixed
- **A Graphite refusal threw away everything Graphite said about it.** Every
  non-2xx response was rendered by pulling a top-level `message` field out of
  the body and falling back to net/http's status name when there wasn't one, so
  a submit Graphite turned down reported `POST .../graphite/submit/pull-requests:
  400 Bad Request` and nothing else — no branch, no field, no reason, and no way
  to tell a stale base sha from a malformed entry without a proxy. The submit
  400 that prompted this was never captured, so the render assumes nothing
  about its shape and quotes the body whatever it carries.

  Refusals now also read `error` and `detail`, quote a validation list given
  under `errors`, and otherwise quote the body itself, whitespace collapsed and
  capped at 512 characters so a stray HTML error page cannot fill the terminal.
  A response with no body at all still falls back to the status name.

## [0.53.0] - 2026-09-01

### Changed
- **`ccx vcs stack submit` rides ship's Graphite API submit, so there is one
  submit implementation left.** 0.52.0 moved ship off `gt submit` and left stack
  submit as the last caller, which meant two submits with different failure
  wording, different push flags, and only one of them maintaining gt's
  `last_submitted_version` — a stack submit therefore left every branch's lease
  behind the head it had just moved. Both now run `gtSubmitStack`: the same
  repo-synced check, the same force-with-lease push per branch base-first, the
  same single submit call, and the same lease written back after each push.

  The submit's parameters became a `gtSubmit` value carrying the command's own
  prefix, so a stack submit's refusals read `stack submit: …` rather than
  `ship: …`. With no caller left, `classifyGTSubmit` and the seven `gt` sentences
  it matched are gone, along with the recorded `submit-*` scenarios in the gt
  golden corpus — that corpus exists to alarm when gt rewords a sentence ccx
  matches, and ccx no longer matches any of `gt submit`'s.

### Fixed
- **A `--no-commit` ship that got stuck told you to re-run the command you just
  ran.** Every graphite refusal after the commit stage — a conflicted restack, a
  branch gt left off its parent, a submit Graphite turned down — closed with "the
  commit already landed, so a plain re-run refuses as an empty commit" and a
  `ccx vcs ship --no-commit …` resume line restating the invocation's own PR
  flags. Under `--no-commit` that line is the command that just failed, and no
  commit landed for it to submit, so the advice was a loop over a claim that was
  not true. Those refusals now say nothing was committed and the working copy is
  untouched, which makes the same invocation the way back in once the problem is
  fixed. The resume line is unchanged for a run that did cut a commit, including
  one that found the commit already in place.

## [0.52.0] - 2026-09-01

### Changed
- **The graphite lane submits over Graphite's API instead of shelling out to
  `gt submit`.** That call cost a Node startup plus a `git for-each-ref` over
  every local branch — six seconds for work that is one HTTP request and a push
  per branch. 0.51.0 took `gt state` and `gt add` off this path for the same
  reason; `gt submit` was the last one left. `ccx vcs stack submit` still runs
  the gt verb and is unchanged.

  Ship now runs `is-repo-synced`, asks `pull-request-info` for each branch's
  open pull request number, calls `pre-submit-pull-requests`, force-pushes each
  branch base-first under a lease, and sends the whole downstack in one submit
  call. The route schemas came out of gt's own debug traces, and they are what
  makes this safe rather than a guess: `title` and `body` are optional on an
  update, so a re-submit omits them and a description someone hand-edited
  survives. Auth was the one piece the traces did not carry, and was confirmed
  by proxying the real binary against the read-only `check-auth` route.

  Each branch's lease is written back to gt's database immediately after its
  own push — the irreversible step — so a failure later in the run cannot
  strand a branch behind a remote head that same run just moved. Getting this
  wrong wedges the retry, and the advice ccx would have printed for it does not
  clear the stale lease.

  Two behaviour changes. A created pull request now carries a body derived from
  the commit, with the `Claude-Session-Id` trailer stripped; `gt submit
  --no-edit` created them empty, which is why ship backfills descriptions
  afterwards. And the lane now needs GitHub repository metadata, which gt used
  to resolve for itself — the lane gate already reads it, but a graphite
  repository without it now fails with a sentence saying so.

## [0.51.0] - 2026-09-01

### Changed
- **The graphite lane reads gt's stack from gt's own database, and stops
  echoing gt's repo-wide nags.** A `ccx vcs ship` on that lane printed
  twenty-four lines of `WARNING:` before any ship output, none of it about the
  ship: it was gt's standing reminder that some branches have diverged from
  its tracking, a repo-wide complaint with its own remedy, repeated in full on
  every gt invocation and echoed once per gt call. No gt flag, environment
  variable or config suppresses it, so the filtering had to happen here.

  Two paths leaked it. Off a terminal, `Diagnostics` re-emitted gt's entire
  stderr whenever any line led with a severity prefix, so one standing nag
  dragged the whole block along; on a terminal, the streaming arm filtered
  nothing at all. Both now drop the reminder and gt's NUX tips line by line,
  keeping gt's own spacing, and a run-scoped set reports each block once
  rather than once per gt call.

  The same ship was slow for an unrelated reason: gt runs `git for-each-ref`
  over every local branch and revalidates it on every call, so `gt state`
  measured 9.2s in a 1791-branch repository. `internal/gtmeta` reads the
  metadata directly — verified at 954/954 entries against a live `gt state`
  with zero mismatches — and `gt add`, which was a `git add` passthrough,
  is gone. `ccx vcs info` in that repository goes from 22.7s to 6.0s.

### Added
- **`ccx vcs prune`** deletes local branches already merged into trunk and
  forgets the graphite metadata rows for branches that no longer exist. It
  deletes with `git branch -d` and never `-D`, refuses any branch a worktree
  holds, and names diverged branches without touching them — their remedy is
  `gt track` or `gt untrack`, and guessing between the two loses work.

## [0.50.0] - 2026-08-31

### Fixed
- **The `# root` line names the tree the call answered from, not the one the
  client declared.** 0.50.0's predecessor gave thirteen MCP tools a root line
  so an answer from the wrong worktree stops reading like an answer from the
  right one, and gave `read`, `grep` and `outline` an explicit `repo` field so
  a caller can redirect one call at another tree. The two disagreed: the line
  was resolved from the declared root while `repo` was applied when the op
  resolved its paths, so a call passing `repo` read one tree and was captioned
  with another's name.

  This is the failure the line exists to prevent, one layer up, and worse than
  the silence it replaced — an unlabelled answer invites the check a confident
  caption suppresses. `rootedResult` now resolves the effective root through
  the existing `callRoot` and re-pins it for the header. Path resolution is
  untouched; `callRoot` already gave the ops the right answer, and the fix
  makes the header ask it the same question rather than a different one. Both
  values still derive from the one snapshot `pinCall` took, so naming the
  answering tree costs none of the protection against a concurrent re-pin.

## [0.49.0] - 2026-08-31

### Fixed
- **The MCP server resolves its project root from the client, not the cwd it
  was spawned in.** The root came from `os.Getwd()`, frozen for the life of
  the process, so no caller could redirect it: a subagent told to work in
  another worktree, a session that moved lanes, or any agent passing a
  repo-relative path got whatever tree the server was born in. Results
  printed repo-relative with no root, so a wrong-tree answer looked exactly
  like a right one and was unfalsifiable from the output alone — and with
  many worktrees pinned to different commits, the answer was a real line
  from a real file, just in a tree nobody asked about. The observed cost: a
  cite from a stale worktree relayed upstream as a live wire bug that was a
  completed rename, a message string copied from that same file into a test
  fake that passed because only the status and code were asserted, and a
  grep returning a file the working commit had deleted.

  Claude Code already declares `roots` and answers `roots/list`, verified
  against v2.1.251, which is why there is no environment-variable fallback.
  `internal/workspace` is the one chokepoint the eleven op-package
  resolutions read through; `internal/cli/*` deliberately does not, because
  the CLI runs in the user's shell where cwd *is* the answer. The client's
  first `file://` root is resolved on the first tool call, memoized, and
  re-armed on `notifications/roots/list_changed` rather than re-read inline,
  since the SDK dispatches notifications synchronously on the connection's
  handler queue. A `ListRoots` error keeps the pin and stays armed; an empty
  or non-`file://` list clears it and memoizes.

  Fixing where ccx thinks it is was half the problem. `rg` and `ast-grep`
  are spawned with `render.Ambient` and inherit the process cwd, so the Go
  side alone would have left paths and anchors disagreeing where they had at
  least been consistently wrong. All four spawn sites now take a threaded
  `render.Dir`, and `format.Run` sets `cmd.Dir`. `runStructOutline` built
  its anchor base from a literal `"."`, which is silently the process cwd
  and which no search for `os.Getwd` would have found.

### Added
- **Thirteen MCP tools name the absolute root that answered, on a `# root`
  line.** Four do not: the three web ops answer from no tree, `ccx_exec_tools`
  is a catalog, and `ccx_exec` and `BashFormat` return a payload the caller
  chose — a prefix turns `40+2` into something its caller cannot parse. The
  rule is that the line goes on views ccx shaped, never on payloads it is
  only carrying. The root is carried in the request context and resolved once
  per call, because tool calls are concurrent and resolving it twice would
  let a re-pin return one tree's bytes under another tree's header.
- **`read`, `grep` and `outline` take the explicit `repo` field `search`
  already had**, on one precedence ladder: explicit `repo`, then the client
  root, then cwd. Threading it revealed that `ccx_code_search` accepted
  `repo` and silently ignored it on `mode: "literal"`, searching the process
  cwd with no error.

## [0.48.0] - 2026-08-29

### Added
- **`ccx vcs status` reads the Graphite merge queue through `gt merge --dry-run`
  and catches a branch reparented out from under its pull request.** The queue
  phase relied on graphite-app's `### Merge activity` comment, which is not
  always posted — two pull requests merged the same day without one, leaving
  the label-event fallback reading `labeled` for a pull request already
  mid-merge, exactly the ambiguity the command exists to resolve. A
  `queue-gt` line now carries `gt merge --dry-run`'s own verdict instead,
  classified into `merging`/`merged`/`not queued`/`not mergeable`/`unknown`
  and quoting gt's sentence; it is downstack-scoped and reported as its own
  line, `--no-queue-probe` skips it, and it shares the 20s cap and process
  group `gtReachable` already needs for a gt verb that can hang.

  Graphite's stack metadata is repo-global, not per-working-copy, so a branch
  can silently pick up another session's tip as its parent while its pull
  request keeps the base it opened against — merging a diff nobody reviewed.
  The check costs nothing extra: gt's parent from `gt state` against the pull
  request's `baseRefName`, both already fetched. A mismatch is now a blocker,
  `blocked gt parents this on someone-elses-lane but PR #12 bases on dev —
  the branch was reparented; restack and re-submit`, and the pull request's
  changed-file count rides beside it on the `pr` line so a diff wider than
  the work is caught by eye.

### Fixed
- **`ccx vcs ship` runs its pre-commit hook suite once instead of twice.**
  prek's exit code cannot separate a genuine finding from a file it just
  fixed, so ship resolved that by running the whole suite again — doubling
  the most expensive thing ship does, since both Go hooks declare
  `pass_filenames: false` and analyze the entire module however small the
  commit. Ship now runs the suite once, adopts what the hooks fixed, and
  commits; CI grades what remains. A nonzero pass has its output surfaced
  rather than swallowed, streamed on a terminal and replayed behind a
  lead-in off one, since that is now the only place a real finding is
  shown; a slow run is announced rather than looking like a hang, and a
  failure says the working copy is left staged.
- **The local lint gate works again.** prek's `golangci-lint` hook runs the
  ambient Go under `GOTOOLCHAIN=local`, and mise's global `go = "latest"`
  had lagged `go.mod`, so every invocation died with `go.mod requires go >=
  1.26.6` — the gate was not slow, it was non-functional, and two gosec
  findings had already reached CI on a commit it should have caught.
  `mise.toml` now pins the toolchain `go.mod` asks for.

## [0.47.0] - 2026-08-28

### Changed
- **A warm `ccx mcp` server holds a third less memory, and gives it back when
  idle.** A server that had served one semantic search sat near a gigabyte for
  the rest of its life, whatever its age. The split was never age or workspace,
  only whether the process had ever searched. Three changes, measured against a
  123K-chunk workspace.

  The BM25 index now stores one `{doc, tf}` int32 pair per (term, document)
  pair. It previously held the same 12M occurrences twice over in string-keyed
  maps, one of them a per-document term-count map that was written and never
  read. That is 610 MB off a warm search, and about 25% faster.

  The embed engine now sizes its WASM linear memory from a 256 MiB ceiling up
  front. It used to grow a 26-page buffer through some twenty
  reallocate-and-copy steps, to reach a model footprint that is fixed at 118 MB
  anyway. The floor every searching process pays drops from 449 MB to 182 MB.

  The resident index cache is now a two-entry LRU that drops an index unused for
  fifteen minutes and returns the pages to the OS, so an abandoned session stops
  holding a monorepo index.

  Search results are byte-identical, verified query by query against the
  previous release and by the existing parity and determinism suites. The BM25
  change is representational only: each document contributes to a term's
  accumulator at most once, so a posting list read in insertion order
  accumulates exactly as map order did. The one behavior change is the idle
  eviction, where the first search after a quiet fifteen minutes pays a reload.

## [0.46.0] - 2026-08-27

### Added
- **`ccx vcs status` reads the merge queue through gt, not only through
  Graphite's comment.** The activity comment the queue phase is derived from is
  not always posted: pull requests enter the queue and merge without one, which
  leaves the comment silent and the merge label already consumed — the two
  states that are hardest to tell apart in the first place. A `queue-gt` line
  now carries gt's own verdict from `gt merge --dry-run`, which reports what
  would merge and terminates without merging anything, and which answers
  `The stack is already merging` where nothing else does. `--no-queue-probe`
  skips it; it is the only call in the command that reaches Graphite.
- **A branch reparented out from under its pull request is a blocker.**
  Graphite's stack metadata is repo-global rather than per-working-copy, so
  concurrent `gt` runs in sibling checkouts can move a branch onto another
  lane's tip. The pull request keeps its original base, the branch no longer
  sits on it, and merging lands a diff nobody reviewed. `status` compares gt's
  parent to the pull request's own `baseRefName` and names the disagreement, and
  puts the pull request's changed-file count on the `pr` line, since a diff
  wider than the work is how this is caught by eye.

- **`ccx vcs status`, which says what the whole stack is waiting on.** Per
  branch, in stack order: its divergence from trunk, whether gt says it sits off
  its parent, its pull request's mergeability, the checks on its head and which
  of them the base branch requires, every standing review and whether it was
  cast on the head, and a `blocked` line per hold. Answering that by hand takes
  a `gh` call per fact per branch; this takes one batched GraphQL round trip for
  the whole stack, so it costs the same at four branches as at one, and reads CI
  through `statusCheckRollup` rather than `gh run list` — a repository on
  Buildkite has no Actions runs to find.

  It also reports **the commit the Graphite merge queue is holding.** The queue
  snapshots a pull request when it admits it, so a push after that lands the
  older commit and drops the rest, silently and with every check green. Nothing
  GitHub serves names that commit: the queue's draft pull request squashes each
  source into one commit carrying its body, the `Graphite / mergeability_check`
  run has an empty output, and `gt` has no queue verb. What GitHub does record is
  when the queue last looked — a merge label going on, and every draft the queue
  opened — and how the head moved since, which is enough to name the held sha and
  the commits a merge would leave behind. A draft counts because the queue cuts a
  new one when a group re-forms, and a re-formed draft picks the push up; dating
  the snapshot from the label alone would cry drift over a queue that had already
  caught up. Where neither exists the field says so rather than guessing.

  Two states GitHub leaves indistinguishable are separated here. `mergeable`
  answers `UNKNOWN` until GitHub has computed the merge commit, so an open pull
  request that comes back unknown is asked once more before the report settles.
  And the queue consumes the merge label on admission and drops it on failure, so
  the label's absence means nothing on its own — the queue's own activity comment
  is read for the verdict, which separates `queued` from `rejected` and quotes
  the reason a rejection gives.

## [0.45.0] - 2026-08-25

### Fixed
- **`ccx vcs ship` can no longer adopt a branch other than the one it named.**
  One ship printed gt refusing to reparent one branch while ccx reported a
  different one untracked, and the remedy it printed, a bare `gt track`,
  reproduced the same mismatch. The track verb named neither its branch nor a
  working copy, so it adopted whatever gt resolved as current instead of the
  branch ccx had computed and reported. It now names its branch positionally,
  and every child ccx spawns runs in a stated working copy with `GIT_DIR` and
  `GIT_WORK_TREE` dropped from its environment, since each outranks the working
  directory for git and for gt through it. A ship from a linked worktree can no
  longer be hijacked by an inherited git location.

### Changed
- **Every `render` runner takes a working copy, stated at the call site.**
  `render.Dir` is a required parameter on all ten runners, and
  `render.Ambient` is the explicit spelling for a child whose answer cannot
  depend on a repository, the same required-positional shape as `gtZeroPolicy`.
  The `*Dir` variants, the `--cwd` and `-C` argv spellings, and the raw `exec`
  bypass are gone; `TestNoArgvWorkingDirectoryFlags` fails on any argv literal
  that would bring one back. A restack conflict still reads "resolve the listed
  files" when it stopped in the working copy you are standing in and names the
  working copy only when it stopped elsewhere; the migration kept both
  wordings.

## [0.44.0] - 2026-08-24

### Fixed
- **A `Read` of a binary file is no longer blocked.** The large-Read guard
  classified by extension — `.png`, `.jpg`, `.jpeg`, `.gif`, `.webp`, `.pdf` and
  `.ipynb` drew a hard block, everything else a windowed 100-line head — so
  reading a screenshot came back BLOCKED, steering to `ccx code outline`, which
  cannot open an image at all. That cost a turn and named an escape hatch that
  does not exist. Claude renders an image; it does not read lines of it, its cost
  is image tokens, not file bytes, and no line window applies. The guard now
  reads the file instead of its name, and matches only one with no NUL byte in
  its first 8000. That is git's own binary heuristic, and it needs no decode
  step, so a multi-byte character split at the window edge cannot misclassify a
  UTF-8 file. Every binary file passes untouched whatever it is called, and
  `.ipynb`, which is JSON, now takes the window like the text it is.

## [0.43.0] - 2026-08-24

### Added
- **`ccx vcs ship -m` is repeatable.** A second `-m` silently replaced the first,
  so `-m "subject" -m "Context: …"` shipped the body alone as the whole commit
  message — and a repository whose commit format mandates labelled paragraphs
  could not be shipped through ccx at all. Every value is now a paragraph of one
  message, a blank line between them, the way `git commit -m -m` and
  `gt create -m -m` already read them. The subject a branch name is derived from
  is still the first line of the first one.
- **`ccx vcs stack`, for a Graphite stack that spans one working copy per
  branch.** A stack worked by several agents at once wants a lane each, and
  nothing cut one: `ccx vcs worktree add` runs a bare `git worktree add` and
  knows nothing about Graphite, while `gt create` cuts its branch in the working
  copy it runs from — the branch switch a lane per agent cannot afford.
  `ccx vcs stack new <name>` cuts the branch directly in the new working copy, so
  the calling one never moves, adopts it onto `--parent`, and prints the lane's
  path. `ccx vcs stack list` names the working copy holding each branch, walking
  the whole stack rather than the downstack — with a lane per branch, the ones
  above this working copy are exactly the ones it cannot check out to ask about.
  `ccx vcs stack submit` restacks every lane and then submits, in that order,
  because `gt submit` validates that a branch sits on its parent before pushing.
  In a jj repository a lane is a git worktree carrying its own colocated jj, so
  it answers to git, gt and jj alike; a jj workspace would leave it with no
  `.git` for gt to read.

### Changed
- **Ship runs the repository's hooks only where the commit lands straight on
  trunk.** It ran prek before every commit, on a branch bound for a pull request
  as readily as on trunk, so a monorepo's suite — formatters, linters, pipeline
  codegen, minutes of it cold — was paid twice for one verdict: once locally, and
  again in the CI that grades the pull request. Ship now reads the decision it
  already made about where the commit goes. A commit appended to trunk is the one
  position no pull request and no CI ever grades, so it is the one that runs
  them; everywhere else — a graphite stack, any new branch, any branch that is
  not trunk — they are skipped, and the skip reaches the push, since `gt submit`
  and `git push` both shell out to git and would otherwise run the pre-push half
  of the suite the commit just skipped. A repository that names no trunk at all
  runs them too, since nothing downstream grades a commit there either.
  `--verify` runs them wherever the commit lands and `--no-verify` skips them on
  trunk too; either flag, passed explicitly, beats the derived default, as does
  the `--yolo` that implies `--no-verify`. The de-duplication is unchanged: a
  pass ccx ran itself still tells the commit verb not to repeat it.
- **`ccx vcs restack` is now `ccx vcs stack restack`**, keeping its `rebase`
  alias. The old path is gone rather than aliased: cobra matches an alias on a
  command's last path segment, so no alias spans the move.
- **The worktree pool moved to `$HOME/.claude/worktrees/<main-basename>`.**
  It minted at `$HOME/.ccx/worktrees/<main-basename>-<repo-key>` before, a path
  no reaper on this machine scans — `~/.claude/worktrees/<repo>/<lane>` is the
  convention every other tool already lives under, so ccx-minted worktrees
  leaked past whatever swept the rest. The repo-key suffix is gone with it:
  the pool is now keyed by the main root's basename alone, so two repositories
  sharing a basename now share a pool too, accepted since nothing here relied
  on the split.

### Fixed
- **A Graphite stack spread across working copies restacks instead of
  deadlocking.** git will not move a branch a sibling checkout has checked out,
  so `gt restack` declines those branches, says so on stdout, and exits 0. Both
  ccx commands built on that read the decline as failure: `ccx vcs ship` refused
  with "gt restack left <branch> off its parent — see gt's output above", and
  `ccx vcs restack` refused before it started. Neither refusal could be acted on,
  because the way out was the command that had just failed, and "see gt's output
  above" showed nothing at all outside a terminal — `gtReport` re-emits
  severity-prefixed stderr, and gt writes that line to stdout with no prefix. Both
  now drive gt once from each working copy holding a branch of the stack,
  bottom-up and ending with this one, which is what `gt`'s own `--cwd` is for. A
  lane's uncommitted work survives; gt stashes it itself. What is left is
  reported with the reason gt gave rather than a pointer to output nobody saw,
  and a conflict names the working copy it stopped in. Ship's segment reads
  `restacked across N working copies` when the sweep was wider than one.

## [0.42.0] - 2026-08-23

### Added
- **`ccx vcs ship` restacks a graphite stack itself instead of refusing it.**
  A `needs_restack` anywhere on the downstack used to end the ship with "run
  `gt restack`, then re-run" — advice nobody parked on a dirty working copy can
  take, since `gt restack` rebases and git refuses a rebase over uncommitted
  changes. Ship now commits first and runs `gt restack --no-interactive` after,
  reporting a `restacked` segment. `gt` exits 0 while declining a branch another
  working copy holds, so the verdict is `gt state` re-read rather than the exit
  code. A conflict is the one manual case left, and the refusal names the exact
  way out: the commit has landed by then, so a plain re-run would refuse as an
  empty commit — it prints the `ccx vcs ship --no-commit` line that submits it,
  restating the `--pr-*` flags as the caller spelled them. A failed `gt submit`
  now names the same resume line instead of "re-run ship", which had the same
  defect.
- **`ccx vcs ship --yolo`.** One switch for "skip the checks": it implies
  `--no-verify`, so ship's own prek pass never runs and the commit gt cuts
  carries `--no-verify`, and it drops every guard ship adds of its own, now and
  as more are added. It drops none today — it was written to skip the
  multi-branch `gt submit --dry-run` probe, which 0.41.0 removed in favour of the
  branch list ship already holds — so against this release it is exactly
  `--no-verify`. It never drops a refusal git or gt would make anyway, and never
  the auto-restack, which is recovery rather than a guard.
- **`-m` is optional when `--pr-title` names the tip.** The title becomes the
  commit subject, and an unscoped `--pr-body-file` its body, with the
  `<details>` wrapper dropped, each `## Heading` folded into a `Heading:`
  paragraph, and blank runs collapsed — so one call writes the commit and the
  pull request it lands as, instead of restating the same words twice. Only an
  unscoped value can feed it: the tip's name comes from the branch plan, which
  that message is an input to.

## [0.41.0] - 2026-08-19

### Added
- **`ccx vcs ship --no-commit` ships a change that is already committed.** With
  the work committed and the working copy clean, ship refused — and the only way
  through was `--amend`, which re-runs a commit-shaped mutation (`jj squash`,
  `git commit --amend`, `gt modify`) over a commit that may already be pushed.
  `--no-commit` drops the commit stage and runs the rest: it pushes the commit in
  place and opens or updates its pull request, which is what the refusal's own
  `jj bookmark move … && jj git push --bookmark …` hint spelled out by hand. The
  motivating case is attaching a body to a PR `gt submit` opened bodyless. It
  refuses a dirty working copy, since uncommitted work would otherwise be left
  out of a branch and a pull request the same run updates, and it cuts no branch:
  placing an existing commit onto a new one is a history rewrite, not a push. The
  empty-working-copy refusal is unchanged for every run that does not pass it.

### Fixed
- **`--new-branch` was refused over an ambiguity it makes irrelevant.** When
  several bookmarks tied for nearest, ship refused before it ever consulted
  `--new-branch` — so a flag whose whole meaning is "do not use the current
  branch" was blocked on naming the current branch. The refusal's own advice
  could not be followed either: `--branch` only breaks the tie by naming one of
  the tied bookmarks, so in a repository where each candidate is held by a
  worktree, the only way through was to hijack one of them. `--new-branch` now
  settles the tie itself, and no longer pays for the unheld-candidate probe it
  never used.
- **`ccx vcs ship` submitted a graphite stack twice.** A downstack deeper than
  one branch ran `gt submit --dry-run` before the real submit, paying a second
  full network pass to print the branch list — a list ship had already resolved
  locally, and printed wrong, since without `--no-stack` the dry run covered the
  upstack the real submit drops. Its report was also discarded outright off a
  terminal. Ship now names the chain from the downstack it already holds and
  submits once. Nothing is lost from the pre-flight: `shipPreflightGT` already
  reads `needs_restack` for the whole downstack, adopts an untracked branch, and
  refuses `--amend` on trunk, all before any commit forms and with no network
  round trip. (Unreleased since turned that read into an auto-restack that runs
  after the commit rather than a refusal before it.)
- **`ccx vcs ship` ran the repo's pre-commit hooks in total silence.** The first
  prek pass was spawned with a nil writer, which routes the child to
  `/dev/null`, so a hook suite that takes minutes — a monorepo's formatters,
  linters, and pipeline codegen — reported nothing at all while it ran, and
  `--no-watch` did not shorten it, since it drops only the CI watch at the very
  end. That pass now streams to stderr on a terminal, with a lead-in line
  separating it from the auto-fix retry that runs the same hooks again. Off a
  terminal it stays quiet: there the only reader is a capture, which would take
  the first pass's pre-fix output for the verdict the retry actually decides.

## [0.40.0] - 2026-08-17

### Added
- **`ccx vcs info` places a working copy inside its repository.** A linked
  checkout — `git worktree add`, `jj workspace add`, or a git worktree carrying
  its own colocated `.jj` — reports its `shape`, the repository's own working copy
  as `main-root`, the admin dir every sibling contends over as `common-dir`, and
  the `repo-key` that separates two siblings from two unrelated repositories.
  Every git-backed checkout reports `trunk-held`, the working copy currently
  holding trunk. That last line is the answer to a `gt restack` that prints
  `Did not restack branch B because it is checked out in worktree W` and then
  exits 0: the branch it skipped is held somewhere else, and nothing else in the
  output said so. A trunk no checkout holds prints nothing — a detached main
  working copy under colocated jj is the usual reason, and it is not a failure.
  A linked worktree of a bare repository, or of one made with
  `git init --separate-git-dir`, reports no `main-root` at all, because there
  is no main working copy — git's own `git worktree list` cannot recover one
  either.
- **`ccx vcs worktree list|add|rm|repair`.** Management verbs for the working
  copies `ccx vcs info` learned to place. `list` reports every checkout git
  registers, each resolved to its shape, with branch, lock, and prunable state
  inline and a `defect` where resolution fails — a dangling gitdir pointer is
  that row's answer, never an exit 1, following the `checkout_error`
  precedent — budget-capped with a withheld count, `--json` for the raw
  report. `add` dispatches on the checkout's shape (`jj workspace add` from a
  jj workspace, `git worktree add` from anything else) and mints the path
  outside the repository tree, under
  `$HOME/.ccx/worktrees/<basename>-<key>/<name>` — a pool keyed by repository
  identity, the key an eight-character digest of the repo key, so every
  sibling of one repository mints into the same directory however far apart
  their roots sit; `--jj colocate` is refused
  with jj's own words, since jj 0.43 rejects a colocated repo inside a git
  worktree. `rm` removes only what `add` minted: a worktree merely sharing the
  name is refused by the path it lives at and left to `git worktree remove`,
  since resolving it by basename would hand rm a tree the user never pointed
  ccx at. It refuses while the target holds trunk and names it — every
  restack rebases onto it — except where no trunk resolves at all, a repo
  with no remote, say — where the guard has nothing to protect and the add/rm
  round trip closes; only the clean miss skips, a lookup that fails still
  errors. A jj workspace is removed by forgetting it and deleting its tree,
  because forget alone leaves a live-looking directory behind — and because
  forget also drops changes jj never snapshotted, rm runs the dirty-tree
  refusal git has and jj lacks, standing down only under `--force`, the flag
  the git lane forwards to `git worktree remove`. The lookup-fails-still-errors
  rule holds where rm resolves its target, too: a workspace whose `.jj/repo`
  pointer is unreadable or resolves to nothing surfaces that failure instead
  of `no working copy named "<name>"` — a refusal reading as a clean miss
  invites deleting the tree by hand, stranding exactly the stale registry
  entry forget-and-delete exists to avoid.
  `repair` re-points a dangling gitdir pointer — the exact breakage
  `info` could already diagnose and nothing could fix — running git from the
  repository the pointer itself names; `--dry-run` prints the command instead
  of running it.
- **`ccx vcs info` reports how each downstack pull request ended, and whether it
  is green.** The one batched query the gt lane already ran for the whole stack
  now also selects each pull request's `state`, `mergedAt`, and head-commit check
  rollup: `--json` entries carry `state`, `merged`, `merged_at`, and `checks`, and
  the report line reads `branch → PR #7 (body, merged, checks success)`. `merged`
  is the verdict `state` alone cannot give. Graphite's merge queue squash-merges a
  whole stack into one trunk commit, so every pull request it lands reports
  `CLOSED` with a null `mergedAt` and no merge commit, closed by the queue's own
  account — which is what separates one the queue landed from one a human
  abandoned. That signature is Graphite's, so only the gt lane reads it.

### Changed
- **`ccx vcs info` reports the states it used to exit 1 on.** A working copy whose
  gitdir pointer resolves to nothing lands in a new `checkout_error` field and a
  `checkout` line rather than aborting the command, and graphite state that cannot
  be walked into a trunk and a downstack lands in `graphite.stack_error` and a
  `stack` line. Both follow the precedent `github_error` set: an input nobody can
  read is what someone runs `info` to find out, and refusing to print the branch,
  the dirtiness, and the repository around it withholds the rest of the answer
  too. `--json` gains `worktree`, `trunk_holder`, `checkout_error`, and
  `graphite.stack_error`; every existing field keeps its shape and meaning, `root`
  included — it is this working copy, never the repository's.
- **Repository caches are keyed on the repository, not the checkout.** The
  GitHub record, the Graphite reachability verdict, and the contribution
  guidelines were each cached per working copy: ccx identified a working copy
  by what manages it and where it sits, and that pair was standing in for a
  third fact — which repository it belongs to. With one checkout the
  conflation is invisible. Across linked worktrees sharing one `.git`, one ref
  namespace, and one Graphite database it is a whole failure class: measured
  here, six checkouts of one repository each held their own cache directory,
  so each paid its own `gh repo view` and its own reachability probe — 20s
  timeout, 6.67s median — for a verdict that is identical by construction. All
  three records now key on the admin dir every sibling shares. The
  semantic-search index deliberately does not — it derives from working-tree
  content, which genuinely differs between siblings. Two things a user will
  observe: every existing cache record is orphaned on first run — the key is
  the directory name, so an old record is never mis-read, only ignored, and
  one refetch per repository restores it — and sibling checkouts now contend
  on one lock rather than N, so total cost drops to one probe, but a single
  command on a cold cache can wait behind a sibling's.
- **The downstack pull-request lookup is one call, not one per branch.**
  `ccx vcs info` and every gt-lane `ccx vcs ship` resolved the downstack's
  pull requests with a `gh pr view` per branch, and ship did it from two
  places that each re-derived the stack, so a two-branch stack cost four
  lookups. It is now a single `gh api graphql` naming every branch: on a
  two-branch stack, a ship with no PR flags went from 2 `gh` calls to 1, and
  one carrying `--pr-body-file` from 5 to 2. Selection is unchanged — no state
  filter and newest first, both matching `gh pr view` — so a branch resubmitted
  after its first pull request closed still resolves to the live one, and
  `--pr-body-file` writes the body there rather than onto the corpse.
- **`ccx vcs reviews` talks to GitHub's API directly instead of shelling out
  to `gh`.** A watch ran four `gh` subprocesses per pull request per 30-second
  poll cycle for its whole life — a three-branch stack watched for ten minutes
  spawned ~243 processes — plus one per target at setup. A cycle is now one
  GraphQL query resolving every open target's state, batched under aliases,
  plus three REST reads per target, with zero subprocesses; setup is at most
  two GraphQL calls however many targets. The new `internal/ghapi` client
  resolves its token in gh's own precedence — `GH_TOKEN`, then `GITHUB_TOKEN`,
  then `gh auth token` — so gh stays the sole authority over its
  keyring-backed store, and re-resolves once on a 401, so a long watch
  survives a rotated token. Pagination follows the `Link: rel="next"` header,
  and a rate-limited request waits out a reset landing within 60s (at most 3
  times) but returns immediately on anything further out: an hour-long
  primary-limit reset is the watch's own 30-second cadence's problem, never
  one call's. A branch with no pull request is now a query answering zero
  nodes rather than an error whose text gets matched — the
  `strings.Contains(err.Error(), "no pull requests found")` test is gone.
- **`ccx vcs ship` breaks a nearest-bookmark tie by who holds the
  candidates.** Two bookmarks at the same nearest position resolved through
  the trunk alias alone; when a sibling working copy has one of them checked
  out, that bookmark is the sibling's, not an equal alternative here. Ship now
  keeps the one candidate no sibling holds and says so — `bookmark <kept>
  (chosen over <other> held in <path>)` — answering only when exactly one is
  left standing, because holder data is not total: a colocated jj working copy
  is detached and reports no holder at all. The same lookup explains the one
  heal git refuses for a reason outside this working copy's own state:
  recovering a detached HEAD onto a branch a sibling holds now names the
  holder instead of surfacing git's bare refusal.

### Fixed
- **`ccx vcs reviews` ended a queue-merged watch as closed.** The terminal verdict
  read `mergedAt` and a `MERGED` state alone, neither of which a pull request the
  Graphite merge queue landed carries — so `ccx vcs reviews` and `ship --reviews`
  both closed a watch of a successful merge with `◆ pr#N closed` and counted it in
  the closed column. On the gt lane the closing account now settles it.
- **`ccx vcs info` failures named a command nobody ran.** Resolving the git lane's
  trunk goes through two helpers ship and restack own, whose errors read
  `ship: git config branch.<b>.remote: …` and
  `restack: git symbolic-ref refs/remotes/origin/HEAD: …` — so a failed report
  sent the reader off to a command they had not invoked. Both helpers now take
  their caller's own prefix.
- **Ignore rules silently stopped applying in a linked git worktree.** A linked
  worktree's `.git` is a file holding a `gitdir:` pointer, not a directory, so
  `ccx repo find` joining `<root>/.git/info/exclude` resolved to nothing —
  every `info/exclude` rule that worked in the main checkout silently stopped
  applying there, no error, just more files than the ignore rules said. The
  same file-not-directory fact put the pointer itself in the listing: the
  walker excludes VCS directories, not files, and ccx walks hidden entries, so
  `ccx repo find ".git"` returned a row from every linked worktree. Both now
  resolve through the common dir.
- **`ccx vcs ship --no-push` left the jj bookmark behind.** The commit landed
  in `@-` but the bookmark never moved — a jj bookmark does not follow
  `jj commit` the way a git branch ref follows `git commit` — so after N
  `--no-push` ships it sat N commits back. The failure was silent and
  deferred: a later `jj git push` pushed the un-moved bookmark and reported
  `Nothing changed`, so the commits looked pushed and were not — reproduced
  live, four successive ships left `main` four commits behind. The move now
  runs inside the `--no-push` branch only; the push path keeps its own,
  because the rebase decision reads `bookmarks(exact:...) & ::@-` and jj's
  `::@-` includes `@-` itself, so a bookmark moved early would suppress a
  rebase the push still needs.
- **`ccx vcs diff` rendered a modified file as a whole-file addition when its
  name carries a rune Go's `%q` escapes.** The jj lane addressed every
  per-file blob read with a `root:%q` fileset pattern, and `%q` spells a
  zero-width joiner, a non-breaking space, or an ideographic space as
  `\uXXXX` — an escape jj's string grammar does not have (its vocabulary is
  `\t \r \n \0 \e \xHH`), so the pattern failed to parse. The existence probe
  then swallowed exactly that failure: an `err == nil &&` read the parse
  error as "path absent from the base revision", the base blob came back
  empty, and the modification rendered as an addition of the whole file —
  exit 0, nothing on stderr, a reviewer reading a diff that was not the diff.
  `ccx vcs show` shares the plan machinery and told the same fiction, and the
  same pattern fed ship's hunk selection, which refused such a path outright.
  Both halves are fixed. Every fileset and revset pattern now goes through
  one escaper writing the only two bytes jj's grammar needs escaped — `\` and
  `"`; raw UTF-8 is legal inside the quotes. And the existence probe
  enumerates instead of probing on both backends, so only an empty listing
  reads as absence and every failure propagates: the git side moves off
  `cat-file -e`, which exits 128 alike for a path the tree lacks and a tree
  it cannot read, onto a `--literal-pathspecs` listing — a name carrying glob
  metacharacters matches itself instead of its neighbors — with the index read
  at stage 0, which a conflicted path never carries.
- **A jj bookmark named with `@` could not ship.** `exact:foo@bar` reads to jj
  as a symbol carrying a remote, so the bookmark move and
  `jj git push --bookmark` both refused to parse it — after the commit had
  already landed — and auto-discovery broke one step earlier: jj quotes a
  name it would otherwise reread as a symbol, so the readback returned the
  name quotes included and ship failed with `bookmark "\"foo@bar\"" not
  found`. Every pattern and revset ship builds now carries the name as jj's
  quoted exact string — Go's `%q`, which the revsets used, writes escapes
  jj's grammar lacks, so a name carrying a rune like a non-breaking space
  broke them the same way — the readback, trunk discovery included,
  round-trips through `escape_json()` and a JSON decode rather than
  reimplementing jj's own escape table, and the recovery hints arrive
  shell-quoted, so the command a refusal says to paste is one jj accepts.
  Such a bookmark is discovered, moved, and pushed intact.
- **`ccx vcs restack` reported success over branches Graphite skipped.** gt
  splits one sync across its two streams and exits 0 either way: it names a
  branch it declined to restack — checked out in a worktree, frozen,
  merging — on stdout, and reports a trunk it could not pull as an
  `ERROR:`-prefixed line on stderr; off a terminal ccx discarded both on a
  zero exit, and the verdict came from before/after SHA comparisons of HEAD
  and the local trunk ref, which gt can fail to advance — a sibling checkout
  holding trunk with conflicting unstaged changes, a trunk that cannot
  fast-forward — while still exiting 0 without declining a single branch. So
  a skipped branch read as restacked, a stack sitting behind the trunk
  everyone else sees read as current, and the one line saying why never
  reached the user. Every stack branch now takes its own ancestry verdict
  against the remote-tracking trunk — the ref gt's own fetch writes before it
  ever touches the local branch; one that does not exist refuses with the
  `git fetch` to run, and the probe asks for it fully qualified, because git
  resolves a short `origin/main` through local branches and tags first, so a
  decoy named `origin/main` would answer in the verified ref's place with
  nothing but a stderr warning. Everything gt printed is kept: a decline is
  read off whichever stream carried it and believed over ancestry — a branch
  gt named never counts as restacked, and one that nonetheless sits on trunk
  says both facts rather than folding into either bucket —
  `restacked 2 of 3 · trunk main · skipped b (frozen; already on refs/remotes/origin/main)`
  vs `skipped b (merging)` — and gt's own `ERROR:`/`WARNING:` lines are
  re-emitted to stderr, so a report that says the stack is behind arrives
  with gt's reason why; exit 0 stays a success, since the verdict already
  carries that fact. And the summary names the working copy holding trunk —
  `trunk main (checked out in /w/trunk)` — because when the whole stack reads
  behind with nothing declined, that checkout is where the pull stopped. A
  pre-flight refuses before gt runs at all when another working copy holds a
  stack branch, since git will not move a branch a sibling checkout has
  checked out.
- **A trunk that is not `main` surfaced git's raw fatal.** With a remote HEAD
  nobody set, resolving the default branch falls back to probing
  `refs/remotes/<remote>/main` then `master` — but the probe ran
  `git show-ref --verify` without `--quiet`, and without it a missing ref is
  a `fatal` at exit 128, never the exit 1 the fallback continues on. The
  `master` arm was unreachable, so `ccx vcs restack` and `ccx vcs info`
  answered any such repo whose trunk is not `main` with git's own
  `not a valid ref` instead of the trunk — or instead of the
  `git remote set-head` hint written for exactly that state.
- **`ccx vcs ship` could adopt a git tag as trunk.** `git symbolic-ref
  --short refs/remotes/origin/HEAD` prints whatever origin/HEAD names at
  exit 0, a tag as readily as a branch, and ship trimmed `origin/` off the
  answer without checking the trim took — so an origin/HEAD pointed at
  `refs/tags/v1` made `v1` the trunk. No branch carries that name, so every
  ship read as off-trunk, and the on-trunk protections — starting a branch on
  someone else's repository rather than committing where a protect hook will
  reject it — silently disarmed. A target outside `origin/` now refuses with
  the `git remote set-head origin -a` to run; the empty answer keeps its one
  meaning, the unresolved ref of a local-only repository. restack and info
  already refused this through their own resolver; ship now matches.
- **`ccx vcs ship`'s hook run refuses a held index lock and scrubs git's
  environment from hook children.** A git index lock another process held
  failed the hooks opaquely; ship now refuses up front with the lock's path
  and mtime, because only the age separates a live sibling session (seconds)
  from a crashed process's leftovers (hours) — and the lock checked is this
  checkout's own, beside its index, which sibling worktrees do not share. And
  hook children inherited `GIT_DIR`/`GIT_WORK_TREE`, each pinning git to
  whatever checkout invoked ccx — which, invoked from a linked worktree, is
  not the checkout being committed; both are scrubbed from the environment
  prek's children see.
- **The first `ccx format` after install could time out.** `runEngine` started
  its 10s per-call deadline before the one-time WASM compile, so the compile
  spent the call's own budget: a cold compile measured 0.35s on a warm host
  and 10.4s under `-race` — past the whole limit. The engine now loads before
  the call deadline starts, so a slow host's first conversion pays the compile
  in full and the 10s bound only the call it was written for.

## [0.39.0] - 2026-07-28

### Fixed
- **The graphite reachability gate was inert in every release since 0.35.0.** The
  gate exists to keep `ccx vcs ship` off the gt lane in a repo Graphite cannot
  submit for — the failure it was written for is a commit cut onto a gt branch
  and then a `gt submit` that refuses. Its probe was capped at 5s. Measured over
  60 runs across three repos, `gt auth --no-interactive` answers in 7.0s at the
  median, 10.9s at p95, and 13.1s at the slowest, with a separate reading at
  17.9s: the cap sat below every single observation, so every probe timed out,
  every timeout read as "unknown", and unknown kept the lane. `ccx vcs info`
  reported `reachable: true` for a probe that never answered. The cap is now 20s,
  and the constant carries the distribution it came from — the 5s value was
  derived from one ~1.5s sample, which is the whole defect.

### Changed
- **An unanswered probe demotes to jj/git instead of keeping the gt lane.** The
  verdict is now three-valued — reachable, refused, unknown — and only an
  explicit yes keeps the lane; gt's own ready line is the only thing that counts
  as consent, so an exit 0 that never confirms submittability is unknown rather
  than assent. A demoted lane names its reason on the ship report line as it
  already did for a refusal. This is deliberately fail-safe: the gate cannot go
  inert again without also being visible, and the cost is that a network blip on
  a genuinely-synced repo pushes a plain branch outside the live stack.
- **An unknown verdict is cached for 60s.** Reachable answers cache for 24h and
  refusals for 1h; unknown now caches too, briefly. Under demote-on-unknown a
  cached unknown is a cached *demotion*, so caching it costs nothing in safety —
  while not caching it makes every command during an outage pay a fresh 20s
  probe to re-derive the same answer. 60s is short enough that a transient blip
  self-heals almost immediately. The on-disk record's schema version bumps, so
  verdicts cached by an older binary read as a miss.
- **`graphite.reachable` in `ccx vcs info --json` is a string, not a boolean.** It
  carries the probe's own verdict — `"yes"`, `"no"`, or `"unknown"` — with a new
  `graphite.reason` explaining anything but a yes, and stays absent for a repo
  never probed at all. A boolean could not distinguish a repo Graphite refuses
  from one nobody could get an answer about, which is exactly the conflation that
  hid the inert gate. The human line gains
  `reachability unknown (gt auth did not answer within 20s)`.
- **A probe cannot be outlived by a process it forked.** The deadline killed `gt`
  itself, but a grandchild holding the inherited stdout pipe kept the read
  blocked, so a forking probe could outlast its own cap. Probes now lead their
  own process group and cancellation SIGKILLs the group; `exec.Cmd.WaitDelay`
  backstops every `render.RunCLI*` helper, which previously would block forever
  on a descendant that outlived its parent. Only the probe path takes the changed
  signal semantics — the unbounded callers get the backstop alone.
- **`vcs.GraphiteRepo` distinguishes "no Graphite config" from "could not tell".**
  It collapsed every lookup failure into "not a graphite repo", so a linked
  worktree whose gitdir pointer git cannot resolve — a broken repository —
  answered the same as an ordinary repo without Graphite. Only a missing config
  answers false now; anything else propagates.
- **`ccx vcs restack` reports a declined graphite lane.** It resolved the lane and
  then dropped the explanation on the floor, so a restack that quietly ran on
  jj/git looked identical to one that took the gt lane. `ship` and `reviews`
  already surfaced this.

## [0.38.0] - 2026-07-28

### Removed
- **BREAKING: `--scope` is gone; `-g/--glob` is the one path selector.** It was a
  second spelling of the same idea, and the code had already admitted as much —
  the glob module owned the metacharacter test that gated scope validation, the
  ripgrep lane *derived* a scope by peeling the anchor off the globs, and a
  file-valued scope was silently coerced into a path operand. Two selectors that
  compose by accident teach a model of narrowing that does not exist, so
  the flag is deleted outright, with no alias and no deprecation window: consumers
  are agents that re-read `--help`, the docs, and the live MCP schema each session,
  and cobra's `unknown flag` is the loud failure the alternative would have hidden.
  Migrate `--scope D` to `-g D`, `--scope D --glob G` to `-g 'D/**/G'` (slash-less
  `G`) or `-g 'D/G'` (slashed `G`), and a file-valued `--scope F` to a positional
  `F` on `code grep` or `-g F` on `vcs diff`/`vcs show`. `code symbol`, `vcs diff`,
  and `vcs show` gain `-g` to replace it; on `repo find` the globs are positionals,
  so `--scope D` becomes a bare `D` operand rather than a flag; `code deps` loses
  selection entirely, since its `--scope` was validated on every call and then read
  by nothing. One frame difference survives the unification: a slashed glob is
  cwd-relative on the search ops and repo-root-relative on `vcs diff`/`vcs show`,
  which filter git's changed-file list rather than walking the tree.
- **BREAKING: the MCP selector fields collapse to one `globs` array.** `glob` and
  `scope` on `ccx_code_grep`, `ccx_repo_find`, `ccx_code_symbol`, `ccx_vcs_diff`,
  and `ccx_code_replace` each become a single ordered `globs: string[]`, so a
  client can express the exclusion and ordering the CLI has taken since 0.37.0
  instead of one glob plus a directory. `ccx_code_deps` drops selection with the
  CLI flag. In `ccx exec`, `grep(text, globs=…)`, `symbol(name, globs=…)`,
  `find(globs)`, and `diff(source, globs=…)` change shape the same way, and
  `deps(path)` loses its parameter.

### Changed
- **`vcs diff`/`vcs show` filter changed files through `MatchGlobs`, not a path
  prefix.** The filter stays stat-free, so a path the diff *deletes* still matches
  the glob naming it — a prefix test that touched the disk would drop exactly the
  files a diff exists to report.
- **`code symbol` takes its outline root from the anchor its includes share.** A
  glob narrower than its anchor, or one that only excludes, then decides membership
  through `MatchGlobs`, and the reference scan carries the same list — so
  `-g '*.go'` narrows a whole-tree lookup, which no directory scope could express.

## [0.37.0] - 2026-07-27

### Changed
- **`--glob` is a repeatable, ordered glob list, with `-g` as its shorthand.**
  `backend.Args.Glob` becomes `Globs []string`, and every engine evaluates the
  list through `backend.MatchGlobs` in ripgrep's dialect: a leading `!` excludes,
  last match wins, includes form an OR-whitelist. Repeating the flag was
  previously silent last-wins — `-g '*.go' -g '*.md'` searched only the Markdown
  — and now returns the union. `ccx repo find` takes several globs the same way.
  A metachar-free glob naming a real directory normalizes to `dir/**`, since
  ripgrep matches nothing against a bare directory name; this is `repo find`'s
  existing rule promoted so every lane shares it.

### Fixed
- **A slashed glob matches the full path instead of collapsing to its basename.**
  `-g 'internal/semsearch/*.go'` was peeled to `-g '*.go'`, which ripgrep matches
  against the basename at any depth, so it returned all 52 `.go` files beneath
  that tree rather than the 2 direct children. Globs now ride in full-path form
  under a relative anchor. An absolute operand is the exception and drops the
  anchor: ripgrep reads a leading `/` as gitignore's root anchor and strips it,
  so an absolute glob matches nothing at all — behavior there is unchanged.
- **`ccx code replace` honors a glob over explicit file operands.** ast-grep's
  `--globs` never filtered an explicit file operand — positively or negatively —
  so `code replace -g '!vendor/**' <file>` searched the file regardless. Explicit
  operands now route through the same prefilter the grep lane uses: directories
  pass through for native recursion, regular files survive only if the glob list
  keeps them, and filtering everything away is a loud error rather than an empty
  result.
- **An absolute glob outside `--scope` no longer silently overrides it.** In
  `repo find`, such a glob re-rooted the walk and ignored the scope that was
  asked for; it now selects nothing, which is what the contradictory input means.

Anchoring stays deliberately strict: it fires only when every include carries the
same literal anchor, because ripgrep applies each `-g` under every operand, so
peeling disjoint anchors would silently widen the search.

## [0.36.0] - 2026-07-27

### Fixed
- **A `grep -v <dep-name>` filter stage no longer blocks the whole pipeline.**
  `grep -rn foo . | grep -v node_modules` was denied with the dep-reader steer —
  a message telling the caller to stop reading dependency source, for a command
  that was excluding it. `v` was missing from the guard's `BOUNDED_BOOL_SHORT`
  arity table, so the tail stage failed to lex; the policy steer then fell back
  to the raw path-like tokens, which carry the *pattern* token, and
  `has_dependency_segment` matched it. Steers run before the pipe escape, so one
  filter stage killed the pipeline. Membership in these tables is arity, never
  rewritability: `-v` still declines the rewrite, pinned by a test, so an
  inverted grep can never become a non-inverted `ccx code grep`. The same hole is
  closed for `--invert-match` and for rg's `-P`/`-U`/`-b` — which means those
  tree-wide floods now block as `grep -P` always has, with the `… | rg` escape
  hatch unchanged. `-V`/`--version` stays out of rg's table, since an
  operand-less rg is tree-shaped and lexing it would block a version probe.
- **A blocked search now names what refused to map.** The flood block offered
  "a PCRE/exotic-regex pattern, an unmappable flag, or a mixed/out-of-repo
  target" and left the reader to guess — which is exactly how the incident above
  got misdiagnosed as an `--include` failure. `grep_parse`/`rg_parse` now return
  a `Decline` carrying the offending flag or pattern verbatim, so the message
  reads ``this one didn't map: the `-rv` bundle carries `-v`, which has no ccx
  equivalent``. Policy steers, which have no parse behind them, stay reasonless
  rather than inventing a cause.
- **Negated globs fail loudly instead of returning the wrong files.** A leading
  `!` in `--glob` was half-wired: with explicit path operands the search routed
  through `doublestar.Match`, which has no top-level negation, so a mixed
  directory-and-file operand list silently dropped the files while the directory
  kept the search alive; and the system-grep fallback emitted a literal
  `--include=!foo`, which grep treats as an fnmatch pattern — zero hits, no
  error. Matching is now negation-aware, and the fallback refuses rather than
  translating. Refusing is deliberate: exclusion is order-dependent (on BSD grep,
  reversing `--include`/`--exclude` lets the excluded file back in) and the
  fallback takes whatever `grep` is on `PATH`, so any mapping is a silent
  semantics fork.

### Added
- **`backend.MatchGlobs`**, an ordered ripgrep-dialect glob evaluator: a leading
  `!` excludes, last match wins, includes form an OR-whitelist, an
  exclusion-only list means everything-except, a slash-less glob matches the
  basename at any depth, and a slashed glob matches the cwd-relative path. It is
  stat-free, so a deleted path still matches. Two rules had to be corrected
  against real ripgrep rather than assumed: rg prunes directories during the
  walk, so an exclusion matching an ancestor kills the subtree and no later
  include revives a file under it — though each ancestor takes its own
  last-match-wins vote, so a later glob matching the directory itself does rescue
  it; and doublestar's `a/**` matches the bare directory `a` where rg's does not,
  compiled away by rewriting a trailing `/**` to `/**/*`. Groundwork for
  collapsing `--glob`/`--scope`/`--exclude` onto one selector.

## [0.35.0] - 2026-07-27

### Fixed
- **The Graphite lane is gated before any mutation.** A live
  `.git/.graphite_repo_config` routed `ccx vcs ship` to the gt lane on its own —
  a file that proves only that `gt init` once ran and carries no repo identity
  at all (trunk names and fetch timestamps, identical in every repo that has
  one), so nothing local can say whether Graphite can actually submit. On repos
  that were not synced, ship committed onto a gt branch and discovered the
  failure at `gt submit` (`ERROR: Graphite could not verify you have access to
  <owner>/<repo>`), leaving a manual rescue: fast-forward trunk to the commit,
  delete the gt branch, push by hand. Three gates now run before anything
  mutates, each demoting to the jj/git lane with the reason in a leading
  `lane <kind> (<reason>)` report segment: `ccx.nogt` set in git config (a
  durable per-repo opt-out), GitHub reporting the repository is someone else's,
  and a `gt auth --no-interactive` probe under a 5s timeout. A timeout or an
  unreachable Graphite server *keeps* the gt lane rather than demoting — a
  network blip must never push a branch outside a real stack. Verdicts cache per
  repo: 24h positive, 1h negative, unknown never. The same resolution now backs
  `ccx vcs restack` (a declined lane falls back to the jj/git rebase) and
  `ccx vcs reviews --stack` (which reports why the lane was declined instead of
  failing on a missing stack).
- **Linked worktrees detect their Graphite config.** `GraphiteRepo` stat'd
  `<root>/.git/.graphite_repo_config`, but `.git` is a *file* in a linked
  worktree, so detection always missed and ship silently took the jj/git lane in
  every one. The config is now resolved through the git common dir — the main
  worktree's `.git`, where it actually lives.
- **A refusal in the plain-git lane leaves the working copy untouched.** The
  lane cut the new branch with `git switch -c` before committing, so a failing
  prek hook or a failing `git commit` returned its error with the user standing
  on a branch that had not existed a moment earlier, and no rollback anywhere.
  The switch-and-commit region now carries a rollback that disarms structurally
  on success; a failure switches back and deletes the branch ship cut, and a
  rollback that itself fails joins its error to the original rather than
  replacing it.
- **The jj lane no longer refuses on a non-trunk bookmark.** `nearest bookmark
  %q is not trunk — pass --bookmark %q` fired on the first ship in every new
  workspace, and the answer was invariably the bookmark the caller was already
  standing on. Ship now appends to it and names it in the report.
- **A derived branch name no longer carries the session trailer.** On trunk the
  gt lane passed the commit message to `gt create`, which derives a branch name
  from it — including the `Claude-Session-Id` trailer ship appends. Ship now
  derives the name itself from the subject alone, before the trailer, and always
  passes it explicitly.

### Added
- **Branch selection resolves before the commit forms**, one decision every lane
  consumes, reported as a `branch <name>` or `created <name>` segment. On trunk
  ship appends in your own repositories and starts a branch elsewhere, so a
  commit is never formed where a `protect-<trunk>` hook will reject it and leave
  it dangling; a detached HEAD or an ambiguous trunk refuses rather than
  guesses. New flags: `--branch <name>` (commit onto that branch, creating it
  here when it does not exist), `--new-branch[=<name>]` (always start one,
  deriving the name from the commit subject when bare — an explicit name is
  spelled `--new-branch=name`, since cobra parses a bare `--new-branch name` as
  a path operand), `--append` (refuse rather than branch on trunk),
  `--allow-trunk` (let `--branch` advance a trunk you do not own), and
  `--parent <branch>` (graphite lane only). `--create` and `--bookmark` remain
  as aliases — of `--new-branch` (deprecated) and `--branch` (jj-only).
- **`ccx vcs ship` owns pull requests in every lane** through repeatable,
  branch-scoped `--pr-title` and `--pr-body-file` (`<branch>=<value>`, a bare
  value applying to the tip; `-` reads stdin once), plus `--no-pr`. The gt lane
  sets the title and body `gt submit --no-edit` leaves empty — the only way a
  downstack PR gets a body at all; the jj/git lane creates the PR it previously
  never opened, with explicit `--repo` and `--base` so a fork does not resolve
  to its parent, and never `--fill`, which would publish the commit's
  `Claude-Session-Id` trailer into the description. A field is written only when
  the invocation restates it, so a re-ship leaves a hand-edited description
  alone, and a ship that names no PR flag makes no `gh pr` call — an unflagged
  ship behaves exactly as before. `--draft`/`--publish` are no longer gt-only
  and convert an existing PR in either direction.
- **`ccx vcs info`** (alias `lane`) reports the lane a mutating command would
  take here and why — vcs kind, root, branch, trunk, dirty state, Graphite
  config/CLI/reachability, the GitHub repository record, and on the gt lane the
  downstack with each branch's PR and whether that PR has a body. `--json`,
  `--refresh`, `--no-gt`. It fails soft when GitHub is unreachable and mutates
  nothing.
- **`ccx vcs guidelines`** (alias `contributing`) fetches and caches a
  repository's contribution documents: every PR-template variant,
  `CONTRIBUTING.md`, the code of conduct, and issue config. It deliberately does
  not summarize — a consumer reproducing a PR template needs it verbatim,
  checkboxes and `<!-- -->` guidance included. The network payload caches for a
  day; local files re-read every run, since a branch switch changes
  `CONTRIBUTING.md` on disk. `--json`, `--refresh`, `--full` (issue-template
  bodies), `--budget` (per document).

## [0.34.0] - 2026-07-26

### Fixed
- **`ccx vcs ship` runs the repo's prek hooks once, not twice.** Ship ran its own
  scoped `uvx prek` pass and then let the commit fire git's `pre-commit` hook,
  which re-ran the same hooks through prek's unstaged-stash path — a path that
  checks out from the current index rather than a pinned tree and reports a
  failed restore only on stderr, so a `gt modify` dropped the staged edits and
  still exited 0. The second run added nothing, so ship now passes `--no-verify`
  to the git and gt commits it has already hooked itself. Repos ship did not hook are untouched:
  no prek config, a missing `uvx`, a jj repo with no `.git`, `--no-verify`, and
  hunk-scoped selections all leave the repo's own git hooks running, as does a
  prek config declaring a `commit-msg` or `prepare-commit-msg` stage, which
  `prek run --files` never reaches.

## [0.33.0] - 2026-07-24

### Changed
- **capt-hook guard pack: fail-open doctrine.** Guards fire only on positively
  identified offenses; every ambiguity — unparseable flags, unstattable operands,
  command substitutions, env prefixes, an untrusted cwd — falls through to allow.
  Any downstream pipe runs raw as post-processing, explicit-file and `~`-operand
  searches run raw, and an unresolvable `ccx` binary never blocks.

### Fixed
- **The grep/rg dependency steer is gitignore-driven.** The dep-reader steer now
  fires only on unambiguous dependency segments (`.git`, `.jj`, `.hg`, `.svn`,
  `.venv`, `node_modules`, `site-packages`, `dist-packages`) or directory
  operands the cwd repo's own `git check-ignore` reports ignored (batched, with
  a per-operand fallback so one out-of-repo operand can't mask an ignored one) —
  searches under `~/.config/`, `.github/`, or `~/.claude/plugins/` run raw again, an
  ignored plain file (`app.log` under `*.log`) stays raw as a bounded search,
  and `node_modules/express` (no leading dot) is now correctly steered. The
  steers also scan parsed operands first, so a pattern that merely looks like a
  dep path (`grep '.venv' README.md`) no longer blocks; raw tokens remain the
  unparseable-flag fallback.

## [0.32.0] - 2026-07-23

### Added
- **Secret masking now covers every content-bearing read surface, not just
  `ccx code read`.** `ccx code grep` masks each file's match+context block as one
  text — so multiline rules like private-key fire across lines — and masks the
  header's query echo; `ccx code symbol` masks doc comments, caller/test rows, and
  degraded matches alongside signatures and bodies; `ccx code outline` masks the
  full source before windowing, so a truncated head window cannot leak a secret's
  prefix; `ccx vcs diff`/`show`/`history` mask per-file hunks (renamed files under
  both the old and new paths), the commit header, and history subjects. Every
  surface reports fired rules in the same footer as read and gains the read lane's
  `reveal_secrets` escape hatch (CLI flag, MCP param, and exec op) — wired to fall
  through to the permission dialog rather than auto-approving raw-secret output.

### Fixed
- **The `ccx exec` discovery probe kills its whole process group on timeout.** The
  `claude mcp list` probe now starts in its own process group, and cancellation
  SIGKILLs the group while the unreaped leader still pins the pgid — descendants of
  a TERM-ignoring child no longer outlive the CLI. Windows keeps the single-process
  behavior.
- **`ccx vcs ship` auto-tracks an untracked trunk bookmark on jj.** In a fresh
  `jj git init --colocate` repo the remote trunk (`main@origin`) arrives untracked,
  so `jj git fetch` never advanced the local bookmark — leaving ship's divergence
  check blind — and `jj git push --bookmark exact:main` refused outright with
  "Non-tracking remote bookmark". Before fetching, ship now scans
  `jj bookmark list <target> --all-remotes` for an untracked same-name counterpart
  and runs `jj bookmark track <target> --remote=<remote>` against the remote the
  counterpart actually sits on — honoring a non-origin remote instead of a
  hard-coded `origin`, and tracking the push target when several remotes carry one.
  The name is passed as an exact string pattern, so a bookmark carrying an `@`
  tracks correctly. Tracking mutates no working-copy state, so a later push refusal
  still leaves the working copy untouched.
- **`ccx vcs ship` survives a remote that advances mid-ship, on both backends.** A
  concurrent push landing between ship's fetch and its push previously surfaced as a
  raw rejection (`... (non-fast-forward)`) — and on jj repos left the local bookmark
  advanced, so even a manual ship re-run tripped the conflicted-bookmark refusal.
  Ship now classifies a rejected push (git's `(non-fast-forward)`/`(fetch first)`
  per-ref reasons; jj's "unexpectedly moved") and re-fetches, re-rebases, and
  re-pushes, up to 3 attempts; the jj lane first reverts its own bookmark move via a
  targeted `jj op revert`, so retries and manual re-runs both start from a clean
  bookmark and a concurrent local session's operations are never rolled back with
  it. Exhausted retries fail with the exact manual recovery steps instead of raw
  stderr.
- **`ccx vcs ship --skip-hunk` refuses on snapshot drift instead of sweeping in a
  foreign hunk.** Skip mode ("commit everything except the named hunks") fail-opened:
  a hunk written to a selected file between `ccx vcs hunks` and the commit was
  silently committed anyway. Ship now fingerprints each hunk-scoped file by its
  listed hunk digests and, at commit time on both backends — the jj diff-tool lane
  carries the set through the selection plan, the git temp-index lane reads it in
  process — refuses a skip-mode commit that carries a hunk absent from that set,
  naming the foreign hunk(s). Only mode is unaffected: its foreign hunks stay
  uncommitted by construction, which is the commit-around-a-concurrent-session
  workflow.

### Changed
- **The git lane of `ccx vcs ship` gains the fetch-first flow the jj lane already
  had**: fetch, ancestor check, and `git rebase --autostash` onto `origin/<branch>`
  before the push; a conflicting rebase aborts back to the pre-rebase state and
  reports the conflicted files; an autostash that conflicts on pop is surfaced with
  `git stash pop` instructions instead of being parked silently. The lane targets
  the branch's configured remote (`branch.<name>.remote`, falling back to origin)
  for the fetch, the rebase base, the push, and the report, instead of hard-coding
  origin. A rejected `--amend` push never auto-retries on either backend, and the
  git amend push now tries a plain push first and force-pushes only with a lease
  pinned to the commit being rewritten — an externally refreshed tracking ref (an
  IDE background fetch, say) can no longer turn the lease into a silent overwrite
  of a concurrent push.

## [0.31.0] - 2026-07-23

### Added
- **AST chunking for TSX, CSS, SCSS, and Vue.** New tree-sitter grammars, pinned to
  the same upstream revisions as semble's language pack, replace line-window chunking
  for these extensions; the embedded grammar set grows ~330 KB to ~4.4 MB. The
  63-repo/1251-query quality gate re-ran benchmark-neutral (overall NDCG@10 delta vs
  semble unchanged at −0.0007).

### Changed
- **`ccx web search` hybrid embeddings now run the native in-process engine.** The
  per-call `uv`/Python model2vec subprocess is gone; web search shares the resident
  WASM engine machinery with code search, on the same pinned `potion-base-8M` model,
  so cached page vectors stay valid. `uv` is no longer required for hybrid ranking —
  without weights (empty cache, offline) web search degrades to BM25-only, and a
  stalled weights download now fails within a bounded window (~5 minutes, the old
  subprocess path's first-run bound, restored for the native engine) instead of
  hanging engine construction.
- **The model-weights cache is namespaced per model** (`models/<repo>/<revision>`),
  making room for the second (web) model; the code model re-downloads once (~30 MB)
  on the first search after upgrade.

### Fixed
- **Gitignore-negated files with unmapped extensions now index** (line-chunked)
  instead of silently vanishing; a repo whose only file is such a file no longer
  errors `no indexable files`.
- **Index-cache crash safety.** The persisted index's manifest, chunks, and vectors
  now share a per-write generation nonce; a crash between the three writes leaves a
  torn cache that rebuilds instead of silently pairing new chunks with stale
  vectors. Existing caches rebuild once (schema bump).
- **Malformed UTF-8 decodes with Python parity end to end.** Invalid byte sequences
  produce one U+FFFD per maximal invalid subsequence (Python `errors="replace"`
  semantics) — including on the production indexing path, which previously collapsed
  each invalid run into a single replacement — matching semble's chunk boundaries
  for malformed files.
- **Embedding calls honor context cancellation** promptly when queued behind other
  work (an in-flight sub-15 ms WASM encode still runs to completion by design).

## [0.30.0] - 2026-07-23

### Changed
- **`ccx code search` and `ccx code related` now run a native in-process semantic
  engine.** The previous implementation shelled out to the external Python `semble`
  package through `uvx`; the whole pipeline — tree-sitter AST chunking, model2vec
  embeddings via an embedded WASM module, hand-rolled BM25, RRF fusion, and a
  code-tuned ranking stack — now runs inside the `ccx` binary, so no external
  process is spawned and `uv` is no longer required for search. Model weights
  (`potion-code-16M-v2`, a pinned HuggingFace revision) download once into a local
  cache on first use. On the semble benchmark (63 repos, 1251 queries, same
  machine) the native engine matches semble's ranking quality (NDCG@10 0.853) and
  is faster on both cold index build and warm query latency. AST chunking covers 19
  languages; other file types fall back to line-window chunking.

### Added
- **Per-request `--content` filter on `ccx code search` and `ccx code related`**, and
  on the MCP `search`/`related` tools (space-separated `code|docs|config|all`,
  default `code docs`) — narrowing by content type is now available over MCP, not
  just the CLI.

## [0.29.0] - 2026-07-21

### Added
- **`ccx code grep --files-with-matches`.** The new `-l` mode prints only the
  relative paths of matching files, with the usual budget cap and explicit overflow
  footer. Glob, scope, case, word, and regex filters remain available; context flags
  are rejected because file-only output has no match frames to expand.
- **`ccx code grep` auto-escalates to regex on zero literal matches.** The literal pass
  runs exactly as before; when it finds nothing and the pattern carries a regex
  metacharacter and compiles, the search reruns as a regex and the header says so —
  `(auto-regex)` on a hit, `no matches (literal or regex)` after a double miss — so
  `a|b` works without `--regex`. Explicit `--regex` output is byte-identical to before,
  metachar-free patterns never rerun, a backslash-bearing pattern stays literal on the
  system-grep fallback (POSIX ERE reads `\v` as `v`), and a BRE-flavored miss (`\|`)
  gets the Rust-syntax hint appended after budget capping so it can't be truncated away.
- **Missing path operands resolve to their unique extension sibling.** The path-taking
  ops (`grep` operands and scopes, `read`, `outline`, `edit`, `history`, structural
  search/replace, `find`/`symbol`/`deps` scopes) resolve `pkg/events` to
  `pkg/events.py` when exactly one `pkg/events.*` exists, prepending a
  `# note: pkg/events → pkg/events.py` line; several candidates error listing them and
  a true miss errors clean at exit 3 instead of surfacing raw engine stderr.
  Glob-shaped operands pass through untouched, `vcs diff` scopes stay exempt (a deleted
  file's diff is legitimate), and `history` never hard-fails a missing path.
- **`ccx code symbol --budget`.** The symbol card joins the budget-capped commands:
  default 2000 tokens on the CLI and MCP surfaces, while `ccx exec` leaves it uncapped
  by contract like every other op.

## [0.28.0] - 2026-07-18

### Changed
- **The grep, rg, and json guard lanes are per-occurrence.** A `;`/`&&`/`|`-joined line
  now splices: the flood-risk grep/rg occurrence rewrites to its ccx equivalent (and the
  json-emitting occurrence wraps in `ccx format --`) while sibling commands survive
  byte-for-byte, where the old lanes blocked or skipped compound lines wholesale. Block
  messages are computed from the live command line via capt-hook 9.28.0's callable
  `block=`, and the search guards now see through wrapper prefixes: a wrapped flood
  search (`sudo grep foo .`) blocks instead of slipping past on the wrapper name —
  wrapped occurrences match-to-block, never match-to-rewrite. The plugin's capt-hook
  floor rises to 9.28.0 and the pack manifest to 0.8.0.

### Added
- **rg gains a grep-style bounded stat lane.** An rg whose operands all stat as regular
  files summing under the read budget runs raw instead of blocking — rg is
  recursive-by-default, so the stat lane doubles as the recursion check. Count/list-only
  flags escape the size cap; `-o`, `--json`, or a `RIPGREP_CONFIG_PATH` in the
  environment forfeit the lane.

## [0.27.0] - 2026-07-18

### Fixed
- **`ccx exec` propagates not-found across the sandbox boundary.** A script that dies on
  a missing path now exits 3 like the direct CLI read: host-op failures carry a
  structured `err_code` through the monty wire, and an uncaught not-found wraps
  `codeexec.ErrNotFound` into the exit taxonomy. A script that catches the error and
  continues still exits 0.
- **`ccx vcs ship` resolves its push target before committing** — a bookmark refusal
  leaves the working copy untouched instead of stranding a commit — and refuses an
  empty working copy instead of cutting an empty duplicate.

## [0.26.0] - 2026-07-17

### Changed
- **`ccx vcs ship` runs the repo's prek pre-commit hooks before committing.** Auto-fixes
  are re-verified and folded into the commit; a hook that still fails after the retry
  aborts the ship with nothing committed. `--no-verify` skips the gate, and hunk-scoped
  ships skip it with a `hooks hunk-skip` report segment.

## [0.25.0] - 2026-07-17


### Changed
- **`ccx code symbol` is native.** Definitions come from a whole-scope ast-grep outline
  index, which resolves the Go types, consts, and vars the old engine never could; extra
  hits rank deterministically behind an `also defined:` line. Docs are extracted from
  source comments and docstrings. `--callers` shows word references with
  enclosing-function attribution and says so in its header; `--callees` is labeled
  syntactic. A miss walks exact → case-insensitive (disclosed) → definition-shaped text
  before exiting 3 with `symbol not found`.
- **`ccx code deps` is native.** Imports come from ast-grep with per-family
  local/std/external classification and `(unresolved)` where resolution would be a guess.
  Dependents come from an import-shape-filtered ripgrep scan scoped to the importing
  language; a language without a sound needle, like Rust or C#, says `dependents not
  scanned` instead of guessing. The output ends with its method line — syntactic, not a
  build graph — and a missing path exits 3.

### Removed
- **The tilth engine is gone.** Every op it served now runs natively, computed fresh from
  the working tree on each call — the stale-index bug class cannot recur. With it went the
  router and `Backend` interface (one dispatch table serves the CLI, the MCP facade, and
  exec), the pinned-binary download machinery, and the regex layers that reparsed engine
  output. semble is the one resident MCP engine, now with a session-level test; the anchor
  canary survives as `TestAnchorsEmittedAcrossOps`, pinning that every native op emits
  content anchors at generation time.

## [0.24.0] - 2026-07-17

### Changed
- **`ccx vcs diff` is native.** Changed symbols come from ast-grep outlines of the
  before/after blobs intersected with natively computed hunks — no external diff engine,
  no regex post-processing. Renames render as `## old → new` (a clean rename says so
  instead of masquerading as a new file), untracked files appear on the git lane, jj-only
  revsets get real per-file hunks instead of `--stat` counts, git-syntax sources
  (`HEAD~1..HEAD`) resolve through git in a colocated repo, symbol classification past 30
  files discloses itself, and `--full` inlines per-file hunks. `ccx vcs show` inherits all
  of it.
- **`ccx code outline` fallback is native.** Markdown gets an anchored ATX heading
  outline; languages without ast-grep outline rules get an honestly-labeled head window
  with a precise `ccx code read --section` continuation pointer — tilth signature mode is
  gone.
- **`ccx vcs history` summarizes commits through the native diff classifier** — the
  per-commit tilth shell-out and its output-scraping regex are deleted; the `(+a/-b)`
  line-count degradation and `(added)` root-commit paths stay.

## [0.23.0] - 2026-07-17

### Added
- **Hunk-scoped ship.** `ccx vcs hunks [paths...]` lists every pending hunk as a stable
  `file:A-B#hash` ref; repeatable `ccx vcs ship --skip-hunk <ref>` / `--only-hunk <ref>`
  commit a file partially. jj cuts the partial commit through its diff-editor protocol in
  one transaction (ccx re-invokes itself as the tool); git goes through a temp index. The
  working copy is never rewritten, excluded hunks stay uncommitted in `@`, an empty or
  drifted selection refuses instead of committing, and refs round-trip from any
  subdirectory. CI installs jj so the live jj-lane tests run there.

### Changed
- **`ccx code read` is served natively.** One `os.ReadFile` shaped into anchored output
  whose header reads `# read path:A-B#hash (k of N lines)`, so stale line labels are
  impossible by construction; tilth's index is no longer consulted. Sections take line
  ranges, `#hash` anchors, and markdown ATX headings (markdown files only); a non-markdown
  symbol lookup is redirected to `ccx code symbol --body`.
- **`ccx repo overview` is native.** Languages, dirs, entry points, manifests, test counts,
  git state, and 90-day churn come from one gitignore-honoring walk plus live git; the MCP
  surface now carries the language census the CLI used to append on its own.
- **ripgrep is the only grep engine.** The tilth literal lane and its stale-zero recheck
  band-aid are gone; every `ccx code grep` runs live ripgrep (system `grep` fills in, with
  its disclosure note), so a zero is a real zero and results honor `.gitignore` on every
  lane. Content anchors are stamped at generation from a per-call line cache, `--expand`
  means context lines around each hit, and the shapes are unchanged from the flagged lane
  agents already saw.

## [0.22.0] - 2026-07-16

### Changed
- **ast-grep is a normal PATH dependency, not a vendored download.** ccx no longer fetches
  a pinned ast-grep release on first use; it resolves `ast-grep` from PATH, probes the
  0.44.0 version floor once per binary path, and errors with an install hint when it's
  absent. The Homebrew formula already installs it; other installs need
  `brew install ast-grep` or `uv tool install ast-grep-cli`.

## [0.21.0] - 2026-07-16

### Added
- **`ccx code edit --match` addresses by exact text instead of a span.** The needle is
  byte-exact and multi-line (a CRLF file normalizes needle and content to its own EOL); zero
  matches error before any write, several error listing each candidate's `line#hash` anchor
  for a scoped re-run, `--at` composes with `--match` to confine the scan to a hash-verified
  span, and `--all` replaces every occurrence with a per-match stanza report in final-file
  coordinates. Content is written verbatim — trailing spaces and a trailing newline land on
  disk untrimmed — and every error path leaves the file byte-identical. Mirrored on the MCP
  `ccx_code_edit` tool (`match`, `all` params).

### Changed
- **`ccx vcs ship` fetches first and auto-rebases onto the target bookmark.** When the trunk
  (or `--bookmark`) target is no longer an ancestor of `@-`, ship rebases the local stack onto
  it and reports a `rebased N commit(s) onto X` segment; any conflict across the rewritten set
  rolls back via `jj op restore` and errors with the conflicted commits plus manual recovery
  steps. A missing or multi-head target bookmark refuses before any mutation, an empty
  `target..@-` refuses to move the bookmark backwards, and a rerun after a failed push takes
  the no-divergence path — resume never rebases twice. Git lane unchanged; `--no-push` still
  skips the network entirely.

### Fixed
- The guard pack pins its three read-only approvers to `PermissionRequest` only, ahead of
  capt-hook flipping the `approve()` default to `PreToolUse | PermissionRequest` — they must
  never compose with `repo_find_nudge` in one PreToolUse dispatch nor override settings deny
  rules.

## [0.19.0] - 2026-07-16

### Added
- **`ccx code read` masks detected secrets by default.** gitleaks' default rules (vendored from
  v8.30.1) run over read output before budget capping on all three lanes — CLI, MCP
  `ccx_code_read`, and the exec `read` host function. A finding of 16+ bytes keeps a 4-byte stub
  and collapses to `…[masked:<rule-id>]` (a shorter finding masks whole), and a footer names the
  fired rules. The noisy `generic-api-key` entropy catch-all fires only on env-shaped files
  (`.env`, `.env.*`, `*.env`, `.envrc`, `credentials`, `.netrc`) — a high-entropy secret
  hardcoded in `.yaml`/`.json`/source is left raw, deliberately: the rule is documented-noisy on
  ordinary source and would repaint lockfile hashes. Masking covers `code read` only;
  `grep`/`outline`/`symbol`/`diff` still emit raw content (backlogged). `--reveal-secrets`
  (`reveal_secrets` on MCP/exec) prints raw and now trips a permission prompt via the guard pack.
  Pack 0.7.0.

## [0.18.0] - 2026-07-15

### Changed
- **`ccx code read` fails loudly on unresolvable paths.** A leading `~` expands textually, the
  target is stat'd before dispatch, and a missing file exits 3 with `path not found` instead of
  silently degrading into a tilth content search. A directory errors with a `ccx code outline`
  pointer — the MCP `ccx_code_read` directory listing is gone, deliberately. The CLI, MCP, and
  exec lanes share the one check.
- **Guard-pack rewrites are per-occurrence.** The cat/sed/head/find/ls/git-pager/curl-dump
  rewrite guards splice only the qualifying command of a compound line (capt-hook 9.15's
  `rewrite_command_occurrences`): `cat big.go; echo done` rewrites the `cat` and keeps the `echo`
  byte-for-byte, `cd src && find . -name '*.go'` rewrites after the `cd` so the glob roots
  correctly, and an unrewritable flood segment blocks the whole line rather than running raw
  beside a rewritten sibling. Any-occurrence conditions close the `git diff; echo done` and
  `cat go.mod; echo x` allow-holes, and `git diff > out.patch` now runs — a file redirect does
  not flood context.
- **The bare-`cat` guard is size-gated.** It rewrites only an existing file over the large-read
  cap, expanding `~` itself and emitting the quoted absolute path — no more frozen-tilde phantom
  searches; small, nonexistent, or `$`-carrying operands run untouched, and a multi-file `cat`
  blocks only when its stat-able operands sum past the cap. Pack 0.6.0; capt-hook floor
  `>=9.15.0`.

### Added
- The common ccx MCP tools — `ccx_code_read`, `ccx_code_grep`, `ccx_code_outline`, `ccx_code_search` — carry the `anthropic/alwaysLoad` tool `_meta` flag, so Claude Code keeps them in the prompt under tool-search deferral (`ENABLE_TOOL_SEARCH`) instead of hiding them behind a `ToolSearch` round-trip. A guard redirect to one lands on an already-loaded tool; the rest of the surface stays deferred, loaded on demand. Per-tool `_meta`, not a server-level `alwaysLoad`, keeps the eager set to the four workhorses and the server's connect non-blocking.

## [0.17.0] - 2026-07-14

### Added
- `ccx vcs ship` takes trailing `[paths...]` to scope the commit: in jj the paths pass through as filesets and the remainder stays in the working copy; in git the blanket `git add -A` gives way to a pathspec-scoped add plus a partial commit. A working copy shared with a concurrent session no longer forces manual `jj` steps.
- The jj push lane only auto-advances the trunk bookmark. A non-trunk nearest bookmark refuses with its name in the error, and the new `--bookmark <name>` flag advances one deliberately; in a plain-git repo the flag is an error. Bookmarks now move by exact name (`exact:` anchored — jj otherwise reads bare names as globs) and push with `--bookmark`, so a second bookmark parked on the same commit no longer rides along; a `--bookmark` name that doesn't resolve refuses with `bookmark not found` instead of jj's silent exit-0 no-op. A scoped jj commit whose fileset matches no changes still ships an empty commit — same as an unscoped ship on a clean working copy.
- `ccx exec` caches MCP discovery on disk per project for 15 minutes, so a warm cache spawns no `claude mcp list` probe; a script that references no reflected tool skips reflection entirely — no probe, no notes. Changing `CCX_EXEC_MCP_ALLOW`/`CCX_EXEC_MCP_DENY` invalidates the cache, `CCX_EXEC_MCP=refresh` forces a fresh probe, and `CCX_EXEC_MCP_TIMEOUT` (Go duration, default `30s`, up from 10s) bounds it — an invalid duration is a hard error.

### Fixed
- A discovery probe that fails past the cache TTL falls back to the last good inventory with a note, and a deadline kill reports `claude mcp list timed out after 30s` instead of the bare `signal: killed`.

## [0.14.0] - 2026-07-13

### Added
- The captain-hook dependency is explicit: `plugin.json` declares `{ "name": "captain-hook", "marketplace": "captain-hook", "version": ">=9.9.0" }` and the repo `marketplace.json` allows the cross-marketplace dependency via `allowCrossMarketplaceDependenciesOn`. The allowance is load-bearing — without it Claude Code silently skips the declared dependency at install and the attached guard pack runs with no dispatcher.
- CI vets the attach-only pack contract: `uvx 'capt-hook>=9.9.0' pack lint plugin` checks the manifest, the canonical attach entry, the dependency floor, the marketplace allowance, and that the pack loads clean.
- The ccx guard pack auto-approves the read-only ccx surface — the server-pinned `mcp__cc-context__ccx_*` query tools and a fail-closed CLI allowlist — so query calls stop hitting permission prompts.

### Fixed
- `install-binary.sh` and the release version check take the first `"version"` match in `plugin.json` — the dependencies block carries version floors of its own, which corrupted the pinned release tag into a multi-line string.
- `ccx vcs show` validates refs behind `--end-of-options`, closing a flag-injection path where a crafted ref could clobber files; `ccx web` refuses link-local and cloud-metadata hosts (SSRF).
- A tilth grep reporting zero matches is re-verified through the live rg engine before being trusted — hits in capped or minified files no longer vanish silently.
- The MCP launch floors the semantic-search dependency at `semble[mcp]>=0.5`.

### Changed
- The SessionStart pack attach runs the canonical attach-only prefix, `uvx --isolated capt-hook pack attach "${CLAUDE_PLUGIN_ROOT}/hooks"`; the `install-binary.sh` entry is unchanged.
- README: the plugin installs from its own marketplace (`cc-context@cc-context`), with the captain-hook marketplace added first so the dependency auto-installs, plus an upgrade note — `claude plugin update` silently skips newly added dependencies. The prior `yasyf/cc-skills` instructions pointed at a marketplace that no longer lists the plugin.
- Docs reposition on the measured benchmark record ([bench/FINDINGS.md](bench/FINDINGS.md)): the README and the ccx skill lead with bounded, structured output and measured accuracy on targeted questions, the `symbol`/`overview` examples are regenerated from the 0.13.0 terse defaults, the exhaustive-enumeration caveat is stated where it applies, and session-level token-savings claims are retired. The shared guides fragment (`cc-skills:ccx`) carries the same scoping to every consuming repo.

## [0.13.0] - 2026-07-12

### Fixed
- Guard pack 0.4.0: the grep guard judges each grep statement on its own flags and operands (per-occurrence, matching the rg guard) instead of requiring the whole Bash line to be a single command. Explicit data-file targets (`.log`/`.json`/…) pass textually with no stat, so files created earlier in the same compound command or addressed relative to an in-command `cd` now run as-is (`-o` is allowed on a data-file target — its output tracks the matched data). Tree-wide, directory, and recursive greps still block, and so do the flood shapes an over-broad allow would miss: `-o` over a source file (its per-match filename/line/byte prefixes multiply output past the size cap), a `GREP_OPTIONS` env that injects flags the parser never sees, a pipe-sink grep that names file operands (it searches the files, ignoring stdin), and flag-supplied empty or `-f`-file patterns.

## [0.12.0] - 2026-07-10

### Changed
- The cc-context plugin no longer registers the `PreToolUse`, `PostToolUse`, or `PreCompact` hook events in `plugin/hooks/hooks.json`. That job moves to the captain-hook plugin (capt-hook 9.0.0 or newer), now the sole registrar of the `uvx capt-hook run <Event>` dispatch commands. Claude Code does not dedupe identical hook commands across sources, so a duplicate registration double-fires every guard. The `SessionStart` entry is unchanged. It still runs pack attach and `install-binary.sh`, and the guard pack dispatches through captain-hook.

## [0.11.0] - 2026-07-10

### Added
- `--regex`/`-E` on `ccx code grep` treats the query as a regular expression (ripgrep by default, `grep -E` ERE as the fallback), and explicit file operands — `ccx code grep <pattern> file1 file2` — scope the search to named paths. Both route to the rg/grep engine, so anchored (`^class `) and multi-file queries that the literal tilth path silently 0-matched now resolve. Wired across the CLI, MCP (`regex`/`paths` on `ccx_code_grep`), and `ccx exec`'s `grep()`.
- Guard pack: a dialect-safe regex `grep` rewrites to `ccx code grep --regex` — a position-aware validator admits only constructs whose semantics are identical in grep's BRE/ERE and Rust's regex (anchors only at the ends, quantifiers never leading, digit-only intervals, no bracket expressions or backslashes); `-F` always stays literal. A bounded `grep` over explicit existing files that ccx cannot express passes straight through when the named files total under the pack's large-read threshold, with positionals emitted after `--` so flag-shaped filenames stay filenames. Tree-wide unmappable shapes still block with a pointer at the `ccx` equivalent.

### Fixed
- `ccx vcs diff --scope <file>` no longer drops the whole diff when tilth attributes zero symbol changes — the collapsed `0 symbols touched` header is expanded and the raw hunk spliced back in, on both the CLI and MCP surfaces, including paths with spaces.
- `ccx vcs diff <bogus-ref>` errors loudly instead of silently reporting no changes; each Git ref endpoint must parse via `git rev-parse`, so multi-value sources like `HEAD^@` keep working.

### Changed
- An unbudgeted `-i`/`-w`/`--regex`/multi-file `ccx code grep` defaults to a 2000-token output cap at the CLI and MCP surfaces; the uncapped `ccx exec` contract is unchanged.

## [0.10.0] - 2026-07-10

### Added
- Dependency-source search: an explicitly anchored `--glob` (a literal directory or file prefix, e.g. `.venv/lib/…/pkg/*.py`) is searched even where ignore rules would hide it, on both the tilth and ripgrep engines and across CLI, MCP, and `ccx exec`. The anchor composes with an explicit `--scope`, and a glob naming an exact file anchors to its parent directory — ripgrep's explicit-path semantics throughout (`--no-ignore-parent` on the rg route).
- `ccx repo locate` resolves Python import names (`cc_transcript` ⇄ `cc-transcript`) and emits both a `repo` row (sibling checkout) and a `package` row (installed site-packages directory + `importlib.metadata` version, interpreter resolved `$VIRTUAL_ENV` → `./.venv` → PATH). The Python row's kind is now `package` (was `python`).
- Guard pack 0.2.0: unpiped `rg` is gated at grep parity — literal-safe invocations rewrite to `ccx code grep` (context flags map to `--expand=<count>`), unmappable ones block with a dependency-source steer (`ccx repo locate <pkg>` → `ccx code grep/outline/read`) — with an exemption when every explicit target is a data file (`.log`/`.json`/`.yaml`/…). Hidden-segment and git-ignored path operands now block for both `grep` and `rg` instead of rewriting to a glob a stale binary would silently 0-match.

### Fixed
- A no-match literal `ccx code grep` no longer exits 2 with tilth's `not found: <path>/<query>` path-fallback error — it prints the house no-match output; a nonexistent `--scope` still fails loudly.
- `ccx repo find --scope` reaches the tilth CLI route (the scope was silently dropped).

## [0.9.0] - 2026-07-09

### Added
- Guard pack: two hooks protecting the cc-guides rendered-artifact regime. A direct `Edit`/`Write`/`MultiEdit`/`NotebookEdit` of a rendered artifact is **blocked** — the predicate fires only when a sibling `.claude/fragments/<repo-relative-target>/layout.toml` exists AND the target's first two lines carry the `cc-guides … | GENERATED` banner, so an unmanaged file or a file that merely contains the word GENERATED is never touched — with a message steering to the fragments plus `cc-guides render`. An edit to a render **source** (any file under `.claude/fragments/`, or `guides/` in the cc-skills content repo) draws a one-shot nudge to re-render and commit the fragments and regenerated artifact together.

## [0.8.0] - 2026-07-08

### Added
- `-i`/`--ignore-case` and `-w`/`--word` on `ccx code grep`, routed to PATH-resolved ripgrep (`--json`, fixed-strings) and reshaped into the house grep format so anchors and budget capping apply unchanged. System `grep -rnFI` is the fallback when `rg` is absent, with filesystem-validated line parsing; hidden and binary files are skipped and `.gitignore` is not applied, disclosed in an engine note. Wired across the CLI, MCP (`ignoreCase`/`word`/`scope` on `ccx_code_grep`), `ccx exec`'s `grep()`, and the proxy dispatch.
- `--scope <path>` on `ccx code grep`, passed through to tilth.
- The plugin installer best-effort ensures ripgrep (`brew install ripgrep`, backgrounded) at session start; skipped silently without brew.
- Guard pack: block-only hooks now rewrite mappable commands in place via `updatedInput`, each with a disclosure note — raw `grep` → `ccx code grep`, bare `git diff`/`git show`/`git log -p <path>`/`jj diff` → the `ccx vcs` equivalents, unpiped `curl`/`wget` page dumps → `ccx web read --full`, unbounded large `Read`s → a 100-line window. Unmappable shapes keep the original block message; rewrites that need a newer binary gate on a `ccx_supports` probe of the installed CLI.

### Fixed
- `ccx vcs show <ref>` resolves git symbolic refs (HEAD, HEAD~N, branches, tags) in jj-colocated repos instead of handing them to `jj log -r`; embedded-`@` sources (`release@1` vs `main@origin`) classify by attempted git resolution, consistently across the show and diff paths.
- rg engine hardening: positional paths ride behind `--` so a flag-like scope cannot be misparsed; base64 `bytes` payloads in `rg --json` output decode instead of emitting blank match lines; the grep fallback's path validation requires regular files, so a directory named like a path prefix cannot steal the split.

### Changed
- CI builds on Go 1.26.5 (GO-2026-5856), uses `actions/cache@v5`, and runs the guard-pack pytest suite over the whole `plugin/hooks/` directory.

## [0.7.0] - 2026-07-08

### Added
- `ccx web` op family: `outline <url>` (heading tree with stable `§` section refs), `read <url> --section <ref>` (budget-capped section subtree with prev/next nav; `--full` for the whole page), and `search <url> "<question>"` (top-k relevant chunks with `§` cites; hybrid BM25 + local embeddings). Pages cache for 24h; `--refresh` refetches. Mirrored over MCP as `ccx_web_outline`/`ccx_web_read`/`ccx_web_search`.

## [0.6.1] - 2026-07-07

### Fixed
- The `ccx exec` host-call size valve now covers structured returns (maps and lists), not only strings — a large non-string host return no longer slips the per-call limit.

## [0.6.0] - 2026-07-07

### Added
- `ccx exec` works on Intel Macs (darwin/amd64) — every platform with uv now runs the sandbox.

### Changed
- The exec sandbox runs pydantic-monty 0.0.18 in a per-run Python subprocess launched via uv (already a formula runtime dependency). The pinned interpreter is 9 releases newer than the embedded binding and includes the upstream fixes for the partial-future-resolution bugs it needed a workaround for.
- Binaries shrink from ~25–27 MB to ~11 MB with the embedded runtime gone.

### Removed
- The embedded gomonty/monty runtime and its dylib.
- macOS notarization and the disable-library-validation entitlement (no dylib left to exempt).

## [0.5.1] - 2026-07-06

### Changed
- Format classifier: a prose-like field of 2 KiB or more unwraps to prose regardless of its share of the payload — a big body (release notes, a PR description) reads better unwrapped than TRON-compressed, even when metadata rides along.
- `ccx format` auto mode keeps the classifier's ranking on near-ties: a later candidate must beat an earlier one by more than 5% in bytes to displace it. The guard that auto output never exceeds compact JSON is unchanged.
- The plugin installer provenance stamp points at the canonical cc-skills template.

### Fixed
- `ccx exec` host calls awaited via `asyncio.gather` could execute more than once: the embedded runtime re-awaits still-pending calls after a partial resume, re-running the host function — a duplicated side-effecting tool call (`sh()`, an MCP tool). Each waiter now memoizes its result, so every host call runs exactly once.

## [0.5.0] - 2026-07-05

### Added
- Brew-first self-provisioning plugin installer: at session start the plugin resolves `ccx` via Homebrew when available, otherwise downloads the bare release binary and verifies its sha256 checksum. The downloaded payload lives under `CLAUDE_PLUGIN_DATA`, durable across plugin updates; `plugin/bin` holds only symlinks.
- Bare per-arch binaries published on each release alongside the archives, with sha256 checksums — the artifact the installer downloads and verifies.
- `ccx format [-- <cmd>]` re-encodes JSON/NDJSON (a wrapped command's stdout, or stdin as a pipe filter) into the leanest encoding for its shape, picked by a classifier: payloads under 200 bytes stay compact JSON; a prose-dominant payload unwraps to the prose plus XML-ish metadata tags; a uniform array of objects becomes a markdown table (small) or a CSV/TSV byte shootout (large), with TOON entering only at 100+ rows when it beats both; repeated nested shapes become TRON; heterogeneous arrays become JSONL; everything else stays compact JSON. Auto output never exceeds compact JSON by bytes; `--format=X` forces one encoder. Exposed over MCP as `BashFormat`.
- A TRON encoder: repeated key-sets compile to class declarations (`class A: region,zone,tier`) with each instance a positional call.

### Changed
- `ccx --version` on release builds prints the exact release tag (e.g. `v0.5.0`).
- `ccx exec` structured returns ride the same classifier as `ccx format` instead of always rendering as TOON or compact JSON.

### Removed
- The version-pinned bootstrap shim (`plugin/bin/ccx`); the self-provisioning installer replaces it.
- `ccx toon`, the `BashToon` MCP tool, and `--force-toon`; `ccx format`, `BashFormat`, and `--format=toon` replace them with no back-compat alias.
- The `ccx hello` placeholder command.

## [0.4.0] - 2026-07-03

### Added
- `ccx exec [script]` runs a Python (monty-subset) script in a sandbox whose async host functions are every ccx query op, a gated `sh(cmd)`, and every stateless MCP server's tools (auto-reflected from `claude mcp list`, no flag needed). Only the script's return value enters context, rendered as TOON or compact JSON and capped at `--budget`. Scripts arrive as an argument, `--file`, or stdin; `--list-tools` prints the host-function catalog and the Python-subset rules. Unavailable on Intel Macs (darwin/amd64 — the embedded monty runtime ships no library there); every other command works.
- `ccx_exec` and `ccx_exec_tools` MCP tools expose the exec surface on the facade, backed by a resident engine.
- `CCX_EXEC_MCP=off` disables MCP auto-reflection; `CCX_EXEC_MCP_DENY` / `CCX_EXEC_MCP_ALLOW` (comma-separated server names) override the stateless classifier. Built-in denies: cc-context itself, `plugin:cc-review:*`, and any command whose basename is `ccx`.

### Changed
- Binaries grow from ~11 MB to ~25–27 MB on monty-supported targets (the embedded Python runtime).

### Fixed
- Command results now print to stdout, not stderr (a cobra wiring bug). Behavior change: scripts that captured results from stderr must read stdout instead.
- Plugin hooks no longer run twice when the host project also wires capt-hook: the plugin attaches its pack once at SessionStart and dispatches every event through the canonical command Claude Code can dedup.

## [0.3.0] - 2026-07-03

### Added
- `ccx vcs ship [-m <msg>]` — jj-aware commit, push, and `gh run watch --exit-status` in one call.
- `ccx vcs show [ref]` — commit message plus a structural per-file diff of one commit.
- `ccx vcs history <path>` — per-commit changed symbols for a file, rename-aware.
- `ccx repo locate <name>` — resolve a sibling repo, Go module, or Python package to its on-disk path; exit 3 when unresolved.
- `ccx toon [-- <cmd>]` re-encodes a command's JSON/NDJSON stdout as TOON (or compact JSON when smaller), passes non-JSON through verbatim, and propagates the exit code; also a pipe filter. Exposed over MCP as `BashToon`. A guard auto-rewrites JSON-flagged commands (`--json`, `-o json`) to run through it.
- Content-hash anchors (`#hash`) on spans across outline, grep, symbol, diff, and search output.
- Guard pack: new blocks on `head`/`tail` of files, `git show`, `git`/`jj log -p`, pager diffs, and manifest `cat`, plus a stateful session gate against full-file and post-edit re-reads.

### Changed
- Breaking: commands are namespaced into `ccx code` / `ccx repo` / `ccx vcs` groups (`ccx outline` becomes `ccx code outline`, `ccx diff` becomes `ccx vcs diff`, and so on) with no back-compat aliases; `ccx toon` and `ccx mcp` stay top-level. MCP tools renamed to match (`ccx_code_read`, `ccx_vcs_diff`, and the rest).

## [0.2.1] - 2026-06-25

### Changed
- `ccx outline` routes through ast-grep, falling back to tilth.

### Fixed
- Structural diffs splice raw textual hunks under tilth's empty `(0 symbols)` sections, jj-aware.
- `ccx symbol` falls back to an ast-grep lookup when tilth misses a Go top-level type declaration.
- tilth's silent "not found" result now surfaces as a real error on both the CLI and MCP surfaces.

## [0.2.0] - 2026-06-23

### Added
- `ccx replace <pattern> <rewrite>` — ast-grep structural find-replace: preview by default, `--apply` to write, `--force` past the 20-file cap. Exposed over MCP as `ccx_replace`.
- `ccx search` routes by query kind: natural language runs semantic (semble), an ast-grep metavar pattern runs structural. `--semantic`/`--structural`/`--literal` override the route; `--explain` prints it.
- ast-grep is bundled through the same resolver as tilth: configured binary, then PATH, then a checksum-verified pinned download.
- Guard pack blocks raw `grep` and auto-rewrites `cat`, `sed` ranges, `ls -R`, and `find` enumeration to their ccx equivalents.

### Changed
- Distribution moved from a goreleaser cask to a Homebrew formula (`brew install yasyf/tap/ccx`) with ast-grep and uv as dependencies.

## [0.1.1] - 2026-06-21

### Changed
- `ccx outline` elides function bodies (signature mode) — roughly 75% smaller output.
- Search snippets default to 10 lines instead of the full chunk.
- `ccx overview` appends a language census.
- The unbounded-Read guard threshold dropped from 50 KB to 20 KB.

### Fixed
- `ccx related` splits `file:line` into the two arguments semble expects.
- The plugin bootstrap shim requested the wrong release asset name and 404'd.

## [0.1.0] - 2026-06-20

### Added
- Initial release: the `ccx` CLI and the `cc-context` facade MCP, a single Go binary over swappable backends — semble for semantic search, tilth for symbols, outlines, and diffs — with token-budgeted output, line numbers, and explicit overflow markers.
- jj-aware diff translation.
- Claude Code plugin: facade-only MCP registration, a bootstrap shim that provisions the `ccx` binary, a capt-hook guard pack that blocks token-heavy primitives (unbounded `Read`, bare `cat`, `ls -R`, broad `git diff`) with escape hatches, and the `ccx` skill.

[0.11.0]: https://github.com/yasyf/cc-context/compare/v0.10.0...v0.11.0
[0.8.0]: https://github.com/yasyf/cc-context/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/yasyf/cc-context/compare/v0.6.1...v0.7.0
[0.6.1]: https://github.com/yasyf/cc-context/compare/v0.6.0...v0.6.1
[0.6.0]: https://github.com/yasyf/cc-context/compare/v0.5.1...v0.6.0
[0.5.1]: https://github.com/yasyf/cc-context/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/yasyf/cc-context/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/yasyf/cc-context/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/yasyf/cc-context/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/yasyf/cc-context/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/yasyf/cc-context/compare/v0.1.1...v0.2.0
[0.1.1]: https://github.com/yasyf/cc-context/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/yasyf/cc-context/releases/tag/v0.1.0
