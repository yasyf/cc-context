// Package mcpserver exposes the static ccx_* tool surface over stdio, serving
// the native ccx ops in-process, with semble as the one resident MCP engine.
package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yasyf/cc-context/internal/backend"
	"github.com/yasyf/cc-context/internal/codeexec"
	"github.com/yasyf/cc-context/internal/deps"
	"github.com/yasyf/cc-context/internal/dispatch"
	"github.com/yasyf/cc-context/internal/find"
	"github.com/yasyf/cc-context/internal/format"
	"github.com/yasyf/cc-context/internal/outline"
	"github.com/yasyf/cc-context/internal/proxy"
	"github.com/yasyf/cc-context/internal/read"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/ripgrep"
	"github.com/yasyf/cc-context/internal/search"
	"github.com/yasyf/cc-context/internal/sessiondocs"
	"github.com/yasyf/cc-context/internal/symbol"
	"github.com/yasyf/cc-context/internal/vcs"
	"github.com/yasyf/cc-context/internal/version"
	"github.com/yasyf/cc-context/internal/workspace"
)

// defaultSnippetLines bounds ccx_code_search result snippets when the caller
// gives no explicit max — semble's own default returns the whole chunk.
const defaultSnippetLines = 10

// SearchIn is the input for ccx_code_search.
type SearchIn struct {
	Query           string `json:"query" jsonschema:"natural-language intent, structural pattern, or literal text"`
	Repo            string `json:"repo,omitempty" jsonschema:"repo root or https git URL; default project root"`
	Mode            string `json:"mode,omitempty" jsonschema:"routing override: auto|semantic|structural|literal (default auto)"`
	Lang            string `json:"lang,omitempty" jsonschema:"structural: language; inferred from extension"`
	Content         string `json:"content,omitempty" jsonschema:"semantic: content types to index for this query; space-separated code|docs|config|all (default \"code docs\")"`
	K               int    `json:"k,omitempty" jsonschema:"max results to return"`
	MaxSnippetLines int    `json:"max_snippet_lines,omitempty" jsonschema:"max lines per result snippet"`
}

// ReplaceIn is the input for ccx_code_replace.
type ReplaceIn struct {
	Pattern string   `json:"pattern" jsonschema:"ast-grep structural pattern; metavars like $A and $$$ for variadic"`
	Rewrite string   `json:"rewrite" jsonschema:"replacement template; reference the same metavars"`
	Paths   []string `json:"paths,omitempty" jsonschema:"files or dirs to scope to; default repo root"`
	Lang    string   `json:"lang,omitempty" jsonschema:"language; inferred from extension"`
	Globs   []string `json:"globs,omitempty" jsonschema:"restrict to files matching these globs (ordered, gitignore-style; ! excludes, last match wins)"`
	Apply   bool     `json:"apply,omitempty" jsonschema:"WRITE the changes; omit for a preview diff"`
	Force   bool     `json:"force,omitempty" jsonschema:"bypass the apply file-count cap"`
	Budget  int      `json:"budget,omitempty" jsonschema:"token budget for the preview"`
}

// EditIn is the input for ccx_code_edit. Content is a pointer so an explicitly
// empty replacement (blank the range) is distinct from an omitted one.
type EditIn struct {
	Path    string  `json:"path" jsonschema:"file to edit in place"`
	At      string  `json:"at,omitempty" jsonschema:"span to replace: line range (\"40-95\"), single line, or anchor (\"15-27#k2fa\" or bare \"k2fa\"); a shifted anchor re-resolves by content"`
	Match   *string `json:"match,omitempty" jsonschema:"exact text to find and replace (byte-exact, multi-line); newlines in the needle and content normalize to the file's EOL (a standalone \\r is preserved); give at, match, or both; fails loudly on 0 matches or on >1 without all"`
	Content *string `json:"content,omitempty" jsonschema:"replacement text; give exactly one of content or delete"`
	Delete  bool    `json:"delete,omitempty" jsonschema:"delete the span; give exactly one of content or delete"`
	All     bool    `json:"all,omitempty" jsonschema:"with match, replace every occurrence"`
	Budget  int     `json:"budget,omitempty" jsonschema:"token budget for the report"`
}

// RelatedIn is the input for ccx_code_related.
type RelatedIn struct {
	Location string `json:"location" jsonschema:"file:line, or an anchor (\"f.go:12#a3fk\"); a shifted anchor re-resolves by content and prepends a \"# anchor …\" note"`
	Repo     string `json:"repo,omitempty" jsonschema:"repo root or https git URL; default project root"`
	Content  string `json:"content,omitempty" jsonschema:"content types to index for this query; space-separated code|docs|config|all (default \"code docs\")"`
}

// OutlineIn is the input for ccx_code_outline.
type OutlineIn struct {
	Path          string `json:"path" jsonschema:"file or directory to outline"`
	Repo          string `json:"repo,omitempty" jsonschema:"repo root a relative path resolves against; default project root"`
	Section       string `json:"section,omitempty" jsonschema:"window a single-file (ast-grep) outline to a line range (\"40-95\" or \"40,95\")"`
	Deep          bool   `json:"deep,omitempty" jsonschema:"ast-grep: include members (struct fields, class methods); default is top-level only"`
	Full          bool   `json:"full,omitempty" jsonschema:"alias for deep: include members"`
	Items         string `json:"items,omitempty" jsonschema:"ast-grep: items to include (imports|exports|structure|all)"`
	Match         string `json:"match,omitempty" jsonschema:"ast-grep: keep items whose name/signature matches this regex"`
	Lang          string `json:"lang,omitempty" jsonschema:"ast-grep: language; inferred from extension"`
	RevealSecrets bool   `json:"reveal_secrets,omitempty" jsonschema:"print detected secrets raw instead of masked"`
	Budget        int    `json:"budget,omitempty" jsonschema:"token budget for the outline"`
}

// ReadIn is the input for ccx_code_read.
type ReadIn struct {
	Path          string `json:"path" jsonschema:"file to read"`
	Repo          string `json:"repo,omitempty" jsonschema:"repo root a relative path resolves against; default project root"`
	Section       string `json:"section,omitempty" jsonschema:"line range (\"40-95\"), heading (\"## Heading\"), or anchor (\"15-27#k2fa\" or bare \"k2fa\"); a shifted anchor re-resolves by content and prepends a \"# anchor …\" note"`
	Full          bool   `json:"full,omitempty" jsonschema:"read the whole file"`
	RevealSecrets bool   `json:"reveal_secrets,omitempty" jsonschema:"print detected secrets raw instead of masked"`
	Budget        int    `json:"budget,omitempty" jsonschema:"token budget for the output; 0 or omitted = default 2000"`
}

// readArgs builds the read backend.Args from a ccx_code_read call, resolving the
// path against the call's repo root and applying the default budget when the
// caller sets none (the codeexec path leaves it zero).
func readArgs(ctx context.Context, in ReadIn) (backend.Args, error) {
	path, err := rootedPath(ctx, in.Repo, in.Path)
	if err != nil {
		return backend.Args{}, err
	}
	a := backend.Args{Path: path, Section: in.Section, Full: in.Full, RevealSecrets: in.RevealSecrets, Budget: in.Budget}
	if a.Budget == 0 {
		a.Budget = read.DefaultBudget
	}
	return a, nil
}

// SymbolIn is the input for ccx_code_symbol.
type SymbolIn struct {
	Name          string   `json:"name" jsonschema:"symbol to grok"`
	Globs         []string `json:"globs,omitempty" jsonschema:"restrict the lookup to files matching these globs (ordered, gitignore-style; ! excludes, last match wins)"`
	Body          bool     `json:"body,omitempty" jsonschema:"include the definition body"`
	Callers       bool     `json:"callers,omitempty" jsonschema:"include the callers list"`
	Callees       bool     `json:"callees,omitempty" jsonschema:"include the callees list"`
	Siblings      bool     `json:"siblings,omitempty" jsonschema:"include the siblings list"`
	Tests         bool     `json:"tests,omitempty" jsonschema:"include the tests list"`
	Full          bool     `json:"full,omitempty" jsonschema:"the full rich output: body plus every list"`
	RevealSecrets bool     `json:"reveal_secrets,omitempty" jsonschema:"print detected secrets raw instead of masked"`
	Budget        int      `json:"budget,omitempty" jsonschema:"token budget for the output"`
}

func symbolArgs(in SymbolIn) backend.Args {
	a := backend.Args{Query: in.Name, Globs: in.Globs, Body: in.Body, Callers: in.Callers, Callees: in.Callees, Siblings: in.Siblings, Tests: in.Tests, Full: in.Full, RevealSecrets: in.RevealSecrets, Budget: in.Budget}
	if a.Budget == 0 {
		a.Budget = symbol.DefaultBudget
	}
	return a
}

// DepsIn is the input for ccx_code_deps.
type DepsIn struct {
	Path   string `json:"path" jsonschema:"file to analyze"`
	Budget int    `json:"budget,omitempty" jsonschema:"token budget for the output; 0 or omitted = default 2000"`
}

// depsArgs builds the deps backend.Args from a ccx_code_deps call, resolving the
// path against the call's root and applying the default budget when the caller
// sets none (the codeexec path leaves it zero).
func depsArgs(ctx context.Context, in DepsIn) (backend.Args, error) {
	path, err := rootedPath(ctx, "", in.Path)
	if err != nil {
		return backend.Args{}, err
	}
	a := backend.Args{Path: path, Budget: in.Budget}
	if a.Budget == 0 {
		a.Budget = deps.DefaultBudget
	}
	return a, nil
}

// GrepIn is the input for ccx_code_grep.
type GrepIn struct {
	Text             string   `json:"text" jsonschema:"text to search for"`
	Repo             string   `json:"repo,omitempty" jsonschema:"repo root to search: the directory the engine runs in, which globs anchor at and relative paths resolve against; default project root"`
	Globs            []string `json:"globs,omitempty" jsonschema:"restrict to files matching these globs (ordered, gitignore-style; ! excludes, last match wins); a glob anchored at a real directory searches even under ignore rules"`
	IgnoreCase       bool     `json:"ignoreCase,omitempty" jsonschema:"case-insensitive; runs the rg/grep engine"`
	Word             bool     `json:"word,omitempty" jsonschema:"whole words only; runs the rg/grep engine"`
	Regex            bool     `json:"regex,omitempty" jsonschema:"force regex (auto-detected on zero literal matches); runs the rg/grep engine"`
	FilesWithMatches bool     `json:"filesWithMatches,omitempty" jsonschema:"list only the paths of files with matches"`
	Paths            []string `json:"paths,omitempty" jsonschema:"search these files or directories; directory operands preserve ignore rules, and naming an ignored path explicitly searches it; resolves a unique extension sibling"`
	RevealSecrets    bool     `json:"reveal_secrets,omitempty" jsonschema:"print detected secrets raw instead of masked"`
	Budget           int      `json:"budget,omitempty" jsonschema:"token budget for the output"`
	Expand           int      `json:"expand,omitempty" jsonschema:"context lines around each hit"`
	After            int      `json:"after,omitempty" jsonschema:"context lines after each match (-A)"`
	Before           int      `json:"before,omitempty" jsonschema:"context lines before each match (-B)"`
	Context          int      `json:"context,omitempty" jsonschema:"context lines around each match (-C)"`
}

// grepArgs builds the grep backend.Args from a ccx_code_grep call, resolving the
// operands against the call's repo root and applying the default budget when the
// caller sets none.
func grepArgs(ctx context.Context, in GrepIn) (backend.Args, error) {
	paths, err := rootedPaths(ctx, in.Repo, in.Paths)
	if err != nil {
		return backend.Args{}, err
	}
	a := backend.Args{Query: in.Text, Globs: in.Globs, IgnoreCase: in.IgnoreCase, Word: in.Word, Regex: in.Regex, FilesWithMatches: in.FilesWithMatches, Paths: paths, RevealSecrets: in.RevealSecrets, Budget: in.Budget, Expand: in.Expand, After: in.After, Before: in.Before, Context: in.Context}
	if a.Budget == 0 {
		a.Budget = ripgrep.DefaultBudget
	}
	return a, nil
}

// FindIn is the input for ccx_repo_find.
type FindIn struct {
	Globs  []string `json:"globs" jsonschema:"globs to match files against (ordered, gitignore-style; ! excludes, last match wins)"`
	Budget int      `json:"budget,omitempty" jsonschema:"token budget for the output; 0 or omitted = default 2000; unlimited listing is the codeexec lane"`
}

// findArgs builds the find backend.Args from a ccx_repo_find call, applying the
// default budget when the caller sets none (the codeexec path leaves it zero).
func findArgs(in FindIn) backend.Args {
	a := backend.Args{Globs: in.Globs, Budget: in.Budget}
	if a.Budget == 0 {
		a.Budget = find.DefaultBudget
	}
	return a
}

// DiffIn is the input for ccx_vcs_diff.
type DiffIn struct {
	Source        string   `json:"source,omitempty" jsonschema:"diff source: uncommitted|staged|<ref> (default uncommitted)"`
	Globs         []string `json:"globs,omitempty" jsonschema:"restrict to changed files matching these globs (ordered, gitignore-style; ! excludes, last match wins)"`
	RevealSecrets bool     `json:"reveal_secrets,omitempty" jsonschema:"print detected secrets raw instead of masked"`
	Budget        int      `json:"budget,omitempty" jsonschema:"token budget for the output"`
}

// OverviewIn is the input for ccx_repo_overview.
type OverviewIn struct{}

// WebOutlineIn is the input for ccx_web_outline.
type WebOutlineIn struct {
	URL    string `json:"url" jsonschema:"web page URL to outline"`
	Budget int    `json:"budget,omitempty" jsonschema:"token budget for the output"`
}

// WebReadIn is the input for ccx_web_read.
type WebReadIn struct {
	URL     string `json:"url" jsonschema:"web page URL to read"`
	Section string `json:"section,omitempty" jsonschema:"section ref from ccx_web_outline (\"2.3\" or \"2.3#k7fq\"); omit or set full for the whole page"`
	Full    bool   `json:"full,omitempty" jsonschema:"read the whole page"`
	Offset  int    `json:"offset,omitempty" jsonschema:"skip this many tokens into the section to page past a budget cap (the footer names the next offset)"`
	Budget  int    `json:"budget,omitempty" jsonschema:"token budget for the output"`
}

// WebSearchIn is the input for ccx_web_search.
type WebSearchIn struct {
	URL    string `json:"url" jsonschema:"web page URL to search"`
	Query  string `json:"query" jsonschema:"the question to ask of the page"`
	K      int    `json:"k,omitempty" jsonschema:"max results to return"`
	Budget int    `json:"budget,omitempty" jsonschema:"token budget for the output"`
}

// ExecIn is the input for ccx_exec.
type ExecIn struct {
	Script string `json:"script" jsonschema:"Python (monty subset); host functions are async — await them; end with asyncio.run(main()) or a bare final expression"`
	Budget int    `json:"budget,omitempty" jsonschema:"max output tokens, 0 = default"`
}

// ExecToolsIn is the input for ccx_exec_tools.
type ExecToolsIn struct{}

// BashFormatIn is the input for BashFormat.
type BashFormatIn struct {
	Command   []string `json:"command" jsonschema:"argv to RUN (no shell); argv[0] is the program, the rest its args"`
	Format    string   `json:"format,omitempty" jsonschema:"output format: auto|toon|tron|csv|tsv|markdown|jsonl|prose|json (default auto = leanest for the shape)"`
	Delimiter string   `json:"delimiter,omitempty" jsonschema:"array delimiter, TOON output only: comma|tab|pipe (default comma)"`
	Indent    int      `json:"indent,omitempty" jsonschema:"spaces per indent level, TOON only (default 2)"`
	Budget    int      `json:"budget,omitempty" jsonschema:"token budget for the output"`
}

// ListCreatedDocumentsIn is the input for list_created_documents.
type ListCreatedDocumentsIn struct {
	Session string `json:"session,omitempty" jsonschema:"Claude session id; defaults to CLAUDE_CODE_SESSION_ID"`
}

const serverInstructions = "Single question → the matching ccx_* tool; pipeline, filter, fan-out, or post-processed output → ccx_exec (catalog once via ccx_exec_tools). Producer outputs carry anchors (path:12#a3fk) and web refs (§2.3) — echo them into ccx_code_read or ccx_web_read to chain. Where the client defers ccx tools behind ToolSearch, load them all in one call: query `ccx`, max_results 20. Tool names may appear under a client-assigned mcp__…__ prefix; call tools exactly as listed in your client's tool inventory. See the `ccx` skill for full workflow and CLI ops."

// Serve creates the proxy (engines connect lazily on first use) and the
// resident sandbox engine, registers the static ccx_* tools, and serves them
// over stdio until ctx is cancelled or the transport closes, handing the
// session on its stdio to a newer installed ccx once it sits idle.
func Serve(ctx context.Context) error {
	ss, err := serve(ctx)
	if !errors.Is(err, errResume) {
		return err
	}
	return reexec(ss)
}

func serve(ctx context.Context) (*mcp.ServerSession, error) {
	dispatch.ConfineIndexBuilds()
	p := proxy.New()
	defer func() { _ = p.Close(context.WithoutCancel(ctx)) }()
	p.StartIdleSweeper(ctx)
	if stop, err := serveProfiles(ctx); err != nil {
		slog.Warn("mcpserver: serve profiles", "err", err)
	} else {
		defer stop()
	}

	inventories, err := codeexec.NewDiskInventoryStore(ctx)
	if err != nil {
		return nil, err
	}
	eng := codeexec.NewEngine(p, codeexec.NewMemoryStore(), codeexec.WithInventoryStore(inventories))
	defer func() { _ = eng.Close() }()

	s := newServer(newRootTracker())
	register(s, p, eng)

	return serveResumable(ctx, s)
}

func newServer(roots *rootTracker) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "cc-context", Version: version.String()}, &mcp.ServerOptions{
		Instructions:            serverInstructions,
		RootsListChangedHandler: roots.rearm,
	})
	s.AddReceivingMiddleware(roots.middleware)
	return s
}

// metaAlwaysLoad is the tool _meta key Claude Code reads to exempt a tool from
// tool-search deferral (ENABLE_TOOL_SEARCH).
const metaAlwaysLoad = "anthropic/alwaysLoad"

// alwaysLoad marks the common ccx tools eager-loaded at session start, so a
// guard redirect to one costs no ToolSearch round-trip.
var alwaysLoad = mcp.Meta{metaAlwaysLoad: true}

// register wires every static tool to a handler that builds backend.Args and
// proxies the call to the matching engine.
func register(s *mcp.Server, p *proxy.Proxy, eng *codeexec.Engine) {
	registerInto(&registrar{srv: s}, p, eng)
}

func registerInto(r *registrar, p *proxy.Proxy, eng *codeexec.Engine) {
	readLocal := ToolAnnotations{ReadOnly: true, Idempotent: true}
	readWeb := ToolAnnotations{ReadOnly: true, Idempotent: true, OpenWorld: true}
	writeLocal := ToolAnnotations{Destructive: true}
	execWorld := ToolAnnotations{Destructive: true, OpenWorld: true}

	addTool(r, &mcp.Tool{
		Name:        "ccx_code_search",
		Description: "Search code by intent (semantic), ast-grep structural pattern, or literal text — routed by query kind. Prefer over grep for where/how. Semantic search covers code+docs by default; pass content to narrow (code|docs|config|all). An https git URL repo runs in a shallow clone ccx keeps and fetches on every call. This server only builds the semantic index of the checkout it started in: any other repo, such a clone included, answers from the index it already has, or errors and points at ccx code grep.",
		Meta:        alwaysLoad,
	}, readLocal, "parallel", searchHandler(p))

	addTool(r, &mcp.Tool{
		Name:        "ccx_code_replace",
		Description: "Structural find-replace (ast-grep): preview a diff by default, or apply — without reading the file into context.",
	}, writeLocal, "sequential", rootedHandler(p, backend.OpReplace, func(ctx context.Context, in ReplaceIn) (backend.Args, error) {
		paths, err := rootedPaths(ctx, "", in.Paths)
		if err != nil {
			return backend.Args{}, err
		}
		return backend.Args{
			Pattern: in.Pattern,
			Rewrite: in.Rewrite,
			Paths:   paths,
			Lang:    in.Lang,
			Globs:   in.Globs,
			Apply:   in.Apply,
			Force:   in.Force,
			Budget:  in.Budget,
		}, nil
	}))

	addTool(r, &mcp.Tool{
		Name:        "ccx_code_edit",
		Description: "WRITE an in-place edit: replace or delete a line range or anchored span. An anchored 'at' is hash-verified — refuses if the span vanished or resolves ambiguously; a bare numeric range is bounds-checked only. Applies immediately (no preview); a moved anchor comes back as a \"# anchor …\" note. Give exactly one of content or delete. match finds an exact byte sequence (optionally scoped by at) and replaces it — newlines in the needle and content normalize to the file's EOL (a standalone \r is preserved); fails loudly on 0 or ambiguous matches; all replaces every occurrence; the report echoes the written lines with fresh anchors.",
	}, writeLocal, "sequential", editHandler(p))

	addTool(r, &mcp.Tool{
		Name:        "ccx_code_related",
		Description: "Find code semantically related to a file:line — follow-up to a search hit. Takes an anchored location too (f.go:12#a3fk). Covers code+docs by default; pass content to narrow (code|docs|config|all). This server only builds the semantic index of the checkout it started in: any other repo answers from the index it already has, or errors.",
	}, readLocal, "parallel", rootedHandler(p, backend.OpRelated, func(ctx context.Context, in RelatedIn) (backend.Args, error) {
		repo, err := rootedPath(ctx, "", in.Repo)
		if err != nil {
			return backend.Args{}, err
		}
		loc, err := rootedLocation(ctx, in.Repo, in.Location)
		if err != nil {
			return backend.Args{}, err
		}
		return backend.Args{Query: loc, Path: repo, Kind: in.Content}, nil
	}))

	addTool(r, &mcp.Tool{
		Name:        "ccx_code_outline",
		Description: "Outline a file or directory — top-level signatures + line numbers, budget-bounded; prefer over reading whole files. --deep/--full adds members. Routes to ast-grep (items, match, section window) or a native fallback (markdown headings, head window) by language.",
		Meta:        alwaysLoad,
	}, readLocal, "parallel", outlineHandler(p))

	addTool(r, &mcp.Tool{
		Name:        "ccx_code_read",
		Description: "Read a file by section, heading, anchor, or whole; pass section to avoid the entire file.",
		Meta:        alwaysLoad,
	}, readLocal, "parallel", rootedHandler(p, backend.OpRead, readArgs))

	addTool(r, &mcp.Tool{
		Name:        "ccx_code_symbol",
		Description: "Grok a symbol: a terse locate card — signature, path:line#anchor, doc, and a refs/tests/siblings counts trailer — one call beats many greps. Body and caller/callee/sibling/test lists expand behind --body/--callers/--callees/--siblings/--tests/--full.",
	}, readLocal, "parallel", handler(p, backend.OpSymbol, symbolArgs))

	addTool(r, &mcp.Tool{
		Name:        "ccx_code_deps",
		Description: "A file's imports (classified local/std/external) and the files that import it (used by), each anchored — budget-bounded, syntactic (not a build graph).",
	}, readLocal, "parallel", rootedHandler(p, backend.OpDeps, depsArgs))

	addTool(r, &mcp.Tool{
		Name:        "ccx_code_grep",
		Description: "Grep literal or regex text across code — globbed or over explicit files; budget-bounded.",
		Meta:        alwaysLoad,
	}, readLocal, "parallel", rootedHandler(p, backend.OpGrep, grepArgs))

	addTool(r, &mcp.Tool{
		Name:        "ccx_repo_find",
		Description: "List files matching globs with per-file token counts — gitignore-honoring, budget-capped; for orientation prefer ccx_repo_overview.",
	}, readLocal, "parallel", handler(p, backend.OpFind, findArgs))

	addTool(r, &mcp.Tool{
		Name:        "ccx_vcs_diff",
		Description: "VCS-aware diff (uncommitted|staged|<ref>), budget-bounded — prefer over a raw git diff pager.",
	}, readLocal, "parallel", handler(p, backend.OpDiff, func(in DiffIn) backend.Args {
		source := in.Source
		if source == "" {
			source = "uncommitted"
		}
		return backend.Args{Source: source, Globs: in.Globs, RevealSecrets: in.RevealSecrets, Budget: in.Budget}
	}))

	addTool(r, &mcp.Tool{
		Name:        "ccx_repo_overview",
		Description: "Repository overview (structure and entry points) — orient here before diving into files.",
	}, readLocal, "parallel", handler(p, backend.OpOverview, func(OverviewIn) backend.Args {
		return backend.Args{}
	}))

	addTool(r, &mcp.Tool{
		Name:        "ccx_web_outline",
		Description: "Web page heading tree with stable section refs, budget-bounded — orient before reading.",
	}, readWeb, "parallel", handler(p, backend.OpWebOutline, func(in WebOutlineIn) backend.Args {
		return backend.Args{URL: in.URL, Budget: in.Budget}
	}))

	addTool(r, &mcp.Tool{
		Name:        "ccx_web_read",
		Description: "Read a web page by section ref (from ccx_web_outline) or whole — pass a section to avoid the whole page.",
	}, readWeb, "parallel", handler(p, backend.OpWebRead, func(in WebReadIn) backend.Args {
		return backend.Args{URL: in.URL, Section: in.Section, Full: in.Full, Offset: in.Offset, Budget: in.Budget}
	}))

	addTool(r, &mcp.Tool{
		Name:        "ccx_web_search",
		Description: "Ask a web page a question — top-k relevant chunks with section-ref cites, budget-bounded.",
	}, readWeb, "parallel", handler(p, backend.OpWebSearch, func(in WebSearchIn) backend.Args {
		return backend.Args{URL: in.URL, Query: in.Query, K: in.K, Budget: in.Budget}
	}))

	addTool(r, &mcp.Tool{
		Name: "ccx_exec",
		Description: "RUN a Python script in a sandbox; async host functions are every ccx op, a gated sh(cmd), and " +
			"reflected MCP tools. It filters in-sandbox — only the return value comes back. Use over 2+ chained " +
			"calls or post-processed output (sweep files, fan out with asyncio.gather). Call ccx_exec_tools first " +
			"for the catalog and subset rules.",
	}, execWorld, "sequential", execHandler(eng))

	addTool(r, &mcp.Tool{
		Name: "ccx_exec_tools",
		Description: "List the host functions a ccx_exec script can call — ccx ops, sh, and reflected MCP tools " +
			"(mutating tools labeled) — plus the allowed Python subset and an example. Call once per session; " +
			"cached until the MCP inventory changes.",
	}, readLocal, "parallel", execToolsHandler(eng))

	addTool(r, &mcp.Tool{
		Name: "BashFormat",
		Description: "RUN a command (argv, no shell) and token-compact its stdout — JSON/NDJSON re-encoded to the " +
			"leanest shape (prose, CSV/TSV, TOON, TRON, JSONL, or compact JSON), other output passes through. " +
			"Use for JSON-emitting commands (gh --json, kubectl -o json) so raw JSON never enters context. It " +
			"executes the command — not a passive converter; it does not take a JSON string.",
	}, execWorld, "sequential", bashFormatHandler())

	addTool(r, &mcp.Tool{
		Name: "ccx_vcs_pr",
		Description: "Read a repository's open pull requests or a named set in one token-bounded call instead of gh pr list or gh pr view. " +
			"Returns each PR's title, draft/ready state, mergeability, rolled-up CI with failing job IDs, review decision, diff size, head SHA and branches, age, and touched files, plus optional body and newest-first issue/review/thread comments.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, readWeb, "parallel", prViewHandler())

	addTool(r, &mcp.Tool{
		Name: "list_created_documents",
		Description: "List every markdown file a Claude session wrote, newest first, with path, modified time, " +
			"title and whether it was recorded or found beside one. Use after a compaction to find documents " +
			"the restore did not show; the restore names the session id to pass.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, readLocal, "parallel", listCreatedDocumentsHandler())
}

// searchHandler classifies the query through search.Route and dispatches the
// routed op, mirroring the CLI so both surfaces behave identically. The semantic
// path keeps semble's compact-snippet default; structural and literal ignore the
// snippet knobs.
func searchHandler(p *proxy.Proxy) func(context.Context, *mcp.CallToolRequest, SearchIn) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in SearchIn) (*mcp.CallToolResult, any, error) {
		ctx = pinCall(ctx)
		in, err := cloneRepo(ctx, in)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		snippet := in.MaxSnippetLines
		if snippet == 0 {
			snippet = defaultSnippetLines
		}
		repo, err := rootedPath(ctx, "", in.Repo)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		a := backend.Args{
			Query:           in.Query,
			Path:            repo,
			Mode:            in.Mode,
			Lang:            in.Lang,
			Kind:            in.Content,
			K:               in.K,
			MaxSnippetLines: snippet,
		}
		op, _, err := search.Route(a)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		if op == backend.OpStructural && repo != "" {
			a.Paths = []string{repo}
		}
		if op == backend.OpGrep {
			if a.Paths, err = rootedPaths(ctx, in.Repo, nil); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
			}
		}
		if ctx, err = pinRepo(ctx, in.Repo); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		out, err := p.Call(ctx, op, a)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		return opResult(ctx, op, out)
	}
}

// editHandler enforces the write's content/delete and location contracts before
// proxying the edit op, which resolves and writes locally without touching an
// engine.
func editHandler(p *proxy.Proxy) func(context.Context, *mcp.CallToolRequest, EditIn) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in EditIn) (*mcp.CallToolResult, any, error) {
		ctx = pinCall(ctx)
		if (in.Content != nil) == in.Delete {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, invalidArgs(errors.New("provide exactly one of content or delete")))
		}
		if in.Match != nil && *in.Match == "" {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, invalidArgs(errors.New("match must be non-empty")))
		}
		if in.All && in.Match == nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, invalidArgs(errors.New("all requires match")))
		}
		if in.At == "" && in.Match == nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, invalidArgs(errors.New("provide at, match, or both")))
		}
		path, err := rootedPath(ctx, "", in.Path)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		a := backend.Args{Path: path, Section: in.At, Delete: in.Delete, All: in.All, Budget: in.Budget}
		if in.Match != nil {
			a.Match = *in.Match
		}
		if in.Content != nil {
			a.Content = *in.Content
		}
		out, err := p.Call(ctx, backend.OpEdit, a)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		return rootHeaderResult(ctx, out)
	}
}

// outlineHandler selects the engine through outline.Route and dispatches the
// routed op, mirroring the CLI so both surfaces behave identically: ast-grep for
// directories and the languages it outlines, the native fallback otherwise.
func outlineHandler(p *proxy.Proxy) func(context.Context, *mcp.CallToolRequest, OutlineIn) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in OutlineIn) (*mcp.CallToolResult, any, error) {
		ctx = pinCall(ctx)
		path, err := rootedPath(ctx, in.Repo, in.Path)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		a := backend.Args{Path: path, Section: in.Section, Deep: in.Deep, Full: in.Full, Items: in.Items, Match: in.Match, Lang: in.Lang, RevealSecrets: in.RevealSecrets, Budget: in.Budget}
		op, note, err := outline.Route(&a)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		if _, _, err := outline.ValidateSection(a, op); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		if ctx, err = pinRepo(ctx, in.Repo); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		out, err := p.Call(ctx, op, a)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		return opResult(ctx, op, note+out)
	}
}

// execHandler runs the script through the resident sandbox engine. MCP has no
// stderr, so engine notes ride along as a trailing [notes] block. The result is
// the script's own return value rather than a view ccx rendered, so it carries
// no root line: a header prepended to a payload the caller chose is one its
// caller cannot parse.
func execHandler(eng *codeexec.Engine) func(context.Context, *mcp.CallToolRequest, ExecIn) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in ExecIn) (*mcp.CallToolResult, any, error) {
		ctx = pinCall(ctx)
		if !codeexec.Supported(ctx) {
			return nil, nil, fmt.Errorf("%s: %s", req.Params.Name, codeexec.UnsupportedReason)
		}
		out, notes, err := eng.Exec(ctx, in.Script, in.Budget)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		return textResult(withNotes(out, notes)), nil, nil
	}
}

// execToolsHandler renders the sandbox catalog — builtin plus reflected
// signatures and the subset rules — with engine notes as a trailing [notes]
// block.
func execToolsHandler(eng *codeexec.Engine) func(context.Context, *mcp.CallToolRequest, ExecToolsIn) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, _ ExecToolsIn) (*mcp.CallToolResult, any, error) {
		ctx = pinCall(ctx)
		if !codeexec.Supported(ctx) {
			return nil, nil, fmt.Errorf("%s: %s", req.Params.Name, codeexec.UnsupportedReason)
		}
		out, notes, err := eng.Tools(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		return textResult(withNotes(out, notes)), nil, nil
	}
}

// withNotes appends notes to text as a trailing [notes] block, one note per
// line.
func withNotes(text string, notes []string) string {
	if len(notes) == 0 {
		return text
	}
	return text + "\n\n[notes]\n" + strings.Join(notes, "\n")
}

// pinCall snapshots the declared root into ctx for the whole of one tool call.
// Calls run concurrently against one process-global pin, so an op and the root
// header naming its answer both read this one snapshot rather than re-reading a
// pin another call can move mid-flight. A root the session's own context already
// declares is that snapshot, so the pin answers only for a session carrying none.
func pinCall(ctx context.Context) context.Context {
	return workspace.WithRoot(ctx, workspace.DeclaredFrom(ctx))
}

// repoScoped is a tool input that names the repo root its call answers against.
// The root line has to name the tree that actually answered, so a handler whose
// input can redirect the call must surface that choice to the result.
type repoScoped[In any] interface {
	repoRoot() string
	withRepo(repo string) In
}

func (in SearchIn) repoRoot() string  { return in.Repo }
func (in RelatedIn) repoRoot() string { return in.Repo }
func (in OutlineIn) repoRoot() string { return in.Repo }
func (in ReadIn) repoRoot() string    { return in.Repo }
func (in GrepIn) repoRoot() string    { return in.Repo }

func (in SearchIn) withRepo(repo string) SearchIn {
	in.Repo = repo
	return in
}

func (in RelatedIn) withRepo(repo string) RelatedIn {
	in.Repo = repo
	return in
}

func (in OutlineIn) withRepo(repo string) OutlineIn {
	in.Repo = repo
	return in
}

func (in ReadIn) withRepo(repo string) ReadIn {
	in.Repo = repo
	return in
}

func (in GrepIn) withRepo(repo string) GrepIn {
	in.Repo = repo
	return in
}

// cloneRepo swaps an https git URL repo for the clone ccx keeps of it before
// anything resolves against it, so every mode and every repo-scoped tool runs
// in that clone rather than in the URL joined to the declared root as a path.
func cloneRepo[In any](ctx context.Context, in In) (In, error) {
	rs, ok := any(in).(repoScoped[In])
	if !ok {
		return in, nil
	}
	dir, ok, err := vcs.RemoteCheckout(ctx, rs.repoRoot())
	if !ok || err != nil {
		return in, err
	}
	return rs.withRepo(dir), nil
}

// pinRepo moves the root a call answers from into ctx, so the op runs in the
// repo the caller named and the result line names the tree that answered. It
// is what makes a repo-scoped call behave as the CLI run from that directory:
// the engine's own cwd is the root, which is where a slashed glob anchors.
//
// It is called after the args are built, never before: the operands resolve
// against the declared root, and a relative repo joined twice names nothing.
func pinRepo(ctx context.Context, repo string) (context.Context, error) {
	root, err := callRoot(ctx, repo)
	if err != nil {
		return nil, err
	}
	return workspace.WithRoot(ctx, root), nil
}

// callRoot resolves the root one tool call answers against: the repo the caller
// named, itself resolved against the declared root when it is relative, else the
// root the MCP client declared. Empty means neither, and the op resolves against
// the process working directory as it always has.
func callRoot(ctx context.Context, repo string) (string, error) {
	declared := workspace.DeclaredFrom(ctx)
	if repo == "" {
		return declared, nil
	}
	if declared == "" || filepath.IsAbs(repo) {
		return filepath.Abs(repo)
	}
	return filepath.Join(declared, repo), nil
}

// rootedPath resolves a caller's path against callRoot. An absolute path, or a
// "~" backend.ResolvePath expands later, already names its own file.
func rootedPath(ctx context.Context, repo, path string) (string, error) {
	if path == "" || filepath.IsAbs(path) || strings.HasPrefix(path, "~") {
		return path, nil
	}
	root, err := callRoot(ctx, repo)
	if err != nil {
		return "", err
	}
	if root == "" {
		return path, nil
	}
	return filepath.Join(root, path), nil
}

// rootedPaths resolves a grep's operands against callRoot. A call naming none
// gets none: pinRepo runs the engine in the root already, and a root operand
// would read as an explicit path, which turns off the anchoring a slashed -g
// needs to match anything.
func rootedLocation(ctx context.Context, repo, loc string) (string, error) {
	path, rest, ok := strings.Cut(loc, ":")
	if !ok || path == "" {
		return loc, nil
	}
	resolved, err := rootedPath(ctx, repo, path)
	if err != nil {
		return "", err
	}
	return resolved + ":" + rest, nil
}

func rootedPaths(ctx context.Context, repo string, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	rooted := make([]string, len(paths))
	for i, path := range paths {
		p, err := rootedPath(ctx, repo, path)
		if err != nil {
			return nil, err
		}
		rooted[i] = p
	}
	return rooted, nil
}

// handler adapts a per-tool Args builder into an MCP tool handler that proxies
// the op and wraps the result text in a tool result; errors carry the called
// tool's name as their prefix.
func handler[In any](p *proxy.Proxy, op backend.Op, args func(In) backend.Args) func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, any, error) {
	return rootedHandler(p, op, func(_ context.Context, in In) (backend.Args, error) { return args(in), nil })
}

// rootedHandler is handler for the tools whose Args builder resolves the
// caller's paths against a repo root, which can fail.
func rootedHandler[In any](p *proxy.Proxy, op backend.Op, args func(context.Context, In) (backend.Args, error)) func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		ctx = pinCall(ctx)
		in, err := cloneRepo(ctx, in)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		a, err := args(ctx, in)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		repo := ""
		if rs, ok := any(in).(repoScoped[In]); ok {
			repo = rs.repoRoot()
		}
		if ctx, err = pinRepo(ctx, repo); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		out, err := p.Call(ctx, op, a)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		return opResult(ctx, op, out)
	}
}

// bashFormatHandler runs the supplied argv through the shared format.Run, the
// in-MCP equivalent of `ccx format -- <argv>`: stdout is converted and capped.
// Any captured stderr is appended as a neutral [stderr] section (many tools
// write to stderr on success), [exit N] is appended only on a non-zero exit, and
// only a non-zero exit flags the result as an error. A spawn failure is returned
// as an error. The result carries no root line: the caller names the argv and
// the output format, so this returns a payload it will parse rather than a view
// ccx shaped, and a header would break it.
func bashFormatHandler() func(context.Context, *mcp.CallToolRequest, BashFormatIn) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in BashFormatIn) (*mcp.CallToolResult, any, error) {
		fm, err := format.ParseFormat(in.Format)
		if err != nil {
			return nil, nil, fmt.Errorf("BashFormat: %w", invalidArgs(err))
		}
		delim, err := bashFormatDelimiter(in.Delimiter)
		if err != nil {
			return nil, nil, fmt.Errorf("BashFormat: %w", invalidArgs(err))
		}
		opts := format.Options{Format: fm, Indent: bashFormatIndent(in.Indent), Delimiter: delim}

		var stderr bytes.Buffer
		out, _, code, err := format.Run(ctx, in.Command, opts, nil, &stderr)
		if err != nil {
			return nil, nil, fmt.Errorf("BashFormat: %w", err)
		}

		text := render.Cap(out, in.Budget)
		if stderr.Len() > 0 {
			text += "\n[stderr]\n" + strings.TrimRight(stderr.String(), "\n")
		}
		if code != 0 {
			text += fmt.Sprintf("\n[exit %d]", code)
		}
		res := textResult(text)
		res.IsError = code != 0
		return res, nil, nil
	}
}

// bashFormatIndent defaults a zero indent to the spec's two spaces.
func bashFormatIndent(indent int) int {
	if indent == 0 {
		return 2
	}
	return indent
}

// bashFormatDelimiter resolves a delimiter name to its TOON delimiter,
// defaulting an empty name to comma.
func bashFormatDelimiter(name string) (format.Delimiter, error) {
	switch name {
	case "", "comma":
		return format.DelimiterComma, nil
	case "tab":
		return format.DelimiterTab, nil
	case "pipe":
		return format.DelimiterPipe, nil
	default:
		return 0, fmt.Errorf("invalid delimiter %q: want comma|tab|pipe", name)
	}
}

func listCreatedDocumentsHandler() func(context.Context, *mcp.CallToolRequest, ListCreatedDocumentsIn) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in ListCreatedDocumentsIn) (*mcp.CallToolResult, any, error) {
		docs, err := sessiondocs.Load(ctx, in.Session)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		out, err := sessiondocs.FormatJSON(docs)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		return textResult(out), nil, nil
	}
}
