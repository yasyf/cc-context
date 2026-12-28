# Read, edit, and output guarantees

- `code read`, `code outline`, `code deps`, and `vcs history` accept multiple
  paths sharing one `--budget` evenly (`--section` takes one path).
- `code edit` verifies the anchor before writing, re-anchors moved spans
  (`# anchor k2fa: line 40 → 44`), preserves CRLF/trailing-newline/mode, and
  returns fresh anchors for chaining. Vanished or ambiguous anchors fail before
  modifying disk.

## Guarantees

- **Content anchors outlive drift:** spans carry short hashes (`L15#k2fa`).
  Durable prose — plans, reviews, notes — can cite `path:line#hash` and resolve
  statelessly even after edits shift line numbers.
- **Explicit budgets and raw fallbacks:** results report size and name anything
  withheld. Escape hatches are always available: `--full`, path-scoped
  `ccx vcs diff`, offset-bounded file reads, or `sh()` inside `ccx exec`.
