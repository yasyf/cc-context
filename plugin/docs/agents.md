# Reader subagents

On-demand handoff details for the `cc-context` plugin agents in `../agents/`.

## ci-triage

Pass a GitHub Actions run id or URL (plus the repo when it's ambiguous). The agent pulls the failing jobs' logs with `gh run view --log-failed` in its own context and returns the root cause, the minimal excerpt proving it, and a concrete next step.

## dep-reader

The agent resolves the package's on-disk source with `ccx repo locate`, reads it through token-bounded ccx views, and returns the answer with `path:line#hash` cites — the dependency's source never enters the caller's context.

## enumerator

The agent gathers candidates through batched independent lanes (LSP references, `ccx code symbol --callers/--callees`, textual grep), verifies each candidate by reading it, and returns the proven set with `path:line#hash` cites, what was ruled out, and whatever its 30-call budget left unverified. Brief it with the membership question only; analysis of each member (call order, which process reaches it, what a change would break) is the caller's work on the returned set.

## pr-review-triage

Pass a PR number (plus a review or comment id when one event is the trigger, and the repo when it's ambiguous). The agent pulls the review threads and the PR diff with `gh` in its own context, reads the cited code locally, and returns per comment a verdict, the concrete change, and a draft reply, plus the `gh api` recipe to post it.

## web-fetch

Pass one URL plus the question or extraction prompt a WebFetch call would carry. The agent reads the page through token-bounded `ccx web` views in its own context and returns only the answer, with `<url> §ref` cites.

## web-researcher

Pass a research question plus any seed URLs. The agent discovers pages with WebSearch, walks them via token-bounded `ccx web` views, and returns synthesized findings with a `<url> §ref` cite per claim.
