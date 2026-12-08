# Composition (`ccx exec`) & JSON re-encoding (`ccx format`)

## `ccx exec`

Use a single `ccx` command for a single question. Reach for `ccx exec` (MCP:
`ccx_exec`) when work is a pipeline — chaining multiple calls, filtering or
projecting output, or fanning out across files. Intermediate output stays in
the sandbox; only the return value enters context, run through the `ccx format`
classifier and capped to `--budget`.

```
ccx exec 'import asyncio
async def main():
    raw = await grep("TODO", globs=["internal/**/*.go"])
    return [ln for ln in raw.splitlines() if "FIXME" not in ln]
asyncio.run(main())'
```

The script can be passed as an argument, `--file <path>`, or stdin
(`--file -`). Never pipe `ccx` output through `| head` or `| tail` — raise
`--budget`, narrow with `--section`/`-g`, or filter in `ccx exec`.

### Sandbox rules & host functions

- **Inspect the catalog once per session:** run `ccx exec --list-tools` (MCP:
  `ccx_exec_tools`) before the first script to see every host function
  signature (`ccx` query ops, `sh`, and reflected MCP tools), the Python-subset
  rules, and a worked example.
- **Python subset:** no classes, no `match`; imports are limited to `re`,
  `json`, `datetime`, and `asyncio` (one module per `import` line). Top-level
  `return` is illegal — wrap logic in `async def main()` and finish with
  `asyncio.run(main())`. Every host function is async: `await` it, and run
  independent calls concurrently with `asyncio.gather(...)`.
- **`sh(cmd)`:** sanctioned host-side bypass of the read guards (enforced by
  its own denylist in `internal/codeexec/sh.go`), safe because only the
  script's filtered return value enters context.

### MCP auto-reflection

- Every stateless MCP server's tools are reflected into the sandbox
  automatically with no flag needed.
- **Fresh instances:** reflected servers spawn anew for the sandbox, so tools
  requiring live session state can misbehave. Control reflection with:
  - `CCX_EXEC_MCP_DENY=<name1,name2>` — exclude servers
  - `CCX_EXEC_MCP_ALLOW=<name1,name2>` — override the classifier to include
  - `CCX_EXEC_MCP=off` — disable reflection entirely
  - `CCX_EXEC_MCP=refresh` — force a fresh discovery probe after adding an MCP
    server
  - `CCX_EXEC_MCP_TIMEOUT=<duration>` — bounds the `claude mcp list` health
    check (Go duration, default `30s`)
- **Discovery cache:** cached per project for 15 minutes (invalidated when
  `ALLOW`/`DENY` change). Scripts that reference no reflected tool skip
  reflection entirely.

## `ccx format` (`BashFormat`)

Default wrapper for commands that emit JSON or NDJSON (`gh --json`,
`kubectl -o json`, `terraform output -json`), or as a pipe filter:

```
ccx format -- gh pr list --json number,title,author
kubectl get pods -o json | ccx format
```

The shape classifier picks the leanest accurate encoding:

| Payload shape | Encoding |
| --- | --- |
| Under 200 bytes | Compact JSON (format deltas are noise) |
| Prose-dominant (one text field ≥ ⅔ of payload, or any ≥ 2 KiB prose field) | Prose text with other fields as XML-ish metadata tags |
| Uniform array of objects, small | Markdown table |
| Uniform array of objects, large | CSV/TSV byte shootout; TOON enters at 100+ rows and wins only when >5% smaller |
| Repeated nested shapes | TRON (class declarations for repeated key-sets) |
| Heterogeneous or log-like array | JSONL |
| Anything else | Compact JSON |

- Near-ties keep the classifier's preferred encoding (a later candidate must
  beat an earlier one by >5% in bytes to displace it).
- Auto output never exceeds compact JSON by bytes; `--format=X` forces a
  specific encoder even when larger.
- Non-JSON output passes through verbatim and the command's exit code is
  propagated.
- Over MCP, `BashFormat` runs the command and returns the compacted output
  (with an optional `format` parameter).
