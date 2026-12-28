# Reader subagents

Six read-only `cc-context:<name>` agents run unbounded reads in their own
context and return cited conclusions:

- `web-fetch` — one URL + prompt in, cited answer out (the WebFetch drop-in).
- `web-researcher` — multi-page research across WebSearch + `ccx web` with
  `<url> §ref` cites per claim.
- `ci-triage` — red GitHub Actions run id in; root cause, minimal log excerpt,
  and next step out.
- `dep-reader` — resolves an installed package (`ccx repo locate`) and answers
  with `path:line#hash` cites without pulling `.venv` or module cache into your
  context.
- `pr-review-triage` — PR number (and optional review/comment id) in; per-point
  verdict, edit, draft reply, and `gh api` recipe out.
- `enumerator` — complete-set membership ("every subclass of X"); sweeps LSP,
  call-graph, and textual lanes in batches, verifies candidates by reading, and
  returns the proven set, ruled-out sites, unverified candidates, and blind
  spots. Pass the membership question only; analyze the returned set yourself.

All six default to `model: sonnet`; override the model at spawn time when the
page, log, or set warrants it.
