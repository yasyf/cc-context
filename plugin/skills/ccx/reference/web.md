# Web pages (`ccx web`)

Web pages follow the same outline → read / search flow as files:

```
ccx web outline https://example.com/docs                   # heading tree with stable § section refs
ccx web read https://example.com/docs --section 2.3        # section subtree + §prev/§next nav (--full for whole page)
ccx web search https://example.com/docs "how do I configure retries"
```

## Search, pagination & PDFs

- **`ccx web search`** returns top-k relevant chunks carrying `<url> §2.3#k7fq`
  cites whose refs echo directly into `ccx web read --section`.
- Ranking is hybrid BM25 + local embeddings via the native in-process WASM
  embedder (no `uv` required). When the embedding model weights are unavailable
  (offline with an empty cache), search degrades to BM25-only and appends a
  note explaining why.
- Pages without heading structure collapse to one section in `outline` — lead
  with `search`, or page through with `read --offset <tokens>` using the next
  offset from the overflow footer.
- PDF URLs extract to markdown via a one-shot `uv` subprocess (`uv` must be on
  `PATH`).

## JS app shells & rendered fetch escalation

When a fetch returns a near-empty client-side JS shell, ccx escalates
automatically to a rendered fetch if a lane is available:

1. Keyed Jina (`JINA_API_KEY`) — also appends the page's links as a `## Links`
   section so nav slugs appear in `outline` and `search`.
2. Firecrawl (`FIRECRAWL_API_KEY`).
3. `agent-browser` CLI on `PATH`.

If no lane is available, ccx serves the thin copy with a note naming what to
set or install — configure one and re-run with `--refresh`.

## Caching, MCP & reader subagents

- Fetched pages and indexes cache for 24 hours; pass `--refresh` on `outline`,
  `read`, or `search` to bypass the TTL.
- MCP mirrors: `ccx_web_outline`, `ccx_web_read`, `ccx_web_search`.
- For a one-shot question about a page without pulling page chunks into your
  context, spawn `cc-context:web-fetch` with the URL and prompt verbatim. For
  multi-page research, spawn `cc-context:web-researcher`.
