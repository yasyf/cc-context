package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yasyf/cc-context/internal/backend"
	"github.com/yasyf/cc-context/internal/codeexec"
	"github.com/yasyf/cc-context/internal/proxy"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/sessiondocs"
	"github.com/yasyf/cc-context/internal/symbol"
)

// ContentBlock is one text or image item returned by a tool call or progress update.
type ContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
}

// MarshalJSON encodes b, always emitting the text field for text blocks.
func (b ContentBlock) MarshalJSON() ([]byte, error) {
	if b.Type == "text" {
		return json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{
			Type: b.Type,
			Text: b.Text,
		})
	}
	type alias ContentBlock
	return json.Marshal(alias(b))
}

// ToolError classifies a tool-level failure in Agent Core Protocol v1 format.
type ToolError struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Hint      string         `json:"hint,omitempty"`
	Retryable *bool          `json:"retryable,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
}

// Progress is an incremental status update emitted during a running tool call.
type Progress struct {
	Message  string
	Progress *float64
	Total    *float64
	Content  []ContentBlock
	Details  any
}

// ProgressFunc handles incremental progress updates for a running tool call.
type ProgressFunc func(Progress)

type progressKey struct{}

// WithProgress attaches fn to ctx so tool execution can stream progress frames.
func WithProgress(ctx context.Context, fn ProgressFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, progressKey{}, fn)
}

// ReportProgress forwards p to any ProgressFunc carried by ctx.
func ReportProgress(ctx context.Context, p Progress) {
	if fn, ok := ctx.Value(progressKey{}).(ProgressFunc); ok && fn != nil {
		fn(p)
	}
}

// ToolAnnotations describes behavioral hints for a catalog tool.
type ToolAnnotations struct {
	ReadOnly    bool `json:"read_only"`
	Destructive bool `json:"destructive"`
	Idempotent  bool `json:"idempotent"`
	OpenWorld   bool `json:"open_world"`
}

// CatalogTool describes one registered ccx tool for transport-neutral discovery.
type CatalogTool struct {
	Name          string
	Description   string
	InputSchema   *jsonschema.Schema
	Annotations   ToolAnnotations
	ExecutionMode string
	Meta          map[string]any
}

// CallOutcome holds the structured result of invoking a catalog tool.
type CallOutcome struct {
	Content           []ContentBlock
	StructuredContent any
	IsError           bool
	Error             *ToolError
}

type catalogEntry struct {
	tool   CatalogTool
	invoke func(ctx context.Context, rawArgs json.RawMessage) *CallOutcome
}

// Catalog exposes ccx's static tool surface and handlers independently of MCP stdio.
type Catalog struct {
	order  []CatalogTool
	byName map[string]catalogEntry
}

type registrar struct {
	srv *mcp.Server
	cat *Catalog
}

type invalidArgsError struct {
	err error
}

func (e invalidArgsError) Error() string { return e.err.Error() }

func (e invalidArgsError) Unwrap() error { return e.err }

func invalidArgs(err error) error { return invalidArgsError{err: err} }

// NewCatalog builds a Catalog backed by p and eng from the shared tool definitions.
func NewCatalog(p *proxy.Proxy, eng *codeexec.Engine) *Catalog {
	cat := &Catalog{byName: map[string]catalogEntry{}}
	registerInto(&registrar{cat: cat}, p, eng)
	return cat
}

// OpenCatalog starts a proxy and sandbox engine for a multi-repo daemon and returns
// the resulting Catalog alongside its shutdown function.
func OpenCatalog(ctx context.Context) (*Catalog, func(context.Context) error, error) {
	p := proxy.New()
	p.StartIdleSweeper(ctx)

	var eng *codeexec.Engine
	if codeexec.Supported(ctx) {
		inventories, err := codeexec.NewDiskInventoryStore(ctx)
		if err != nil {
			_ = p.Close(context.WithoutCancel(ctx))
			return nil, nil, err
		}
		eng = codeexec.NewEngine(p, codeexec.NewMemoryStore(), codeexec.WithInventoryStore(inventories))
	}

	cleanup := func(closeCtx context.Context) error {
		var engErr error
		if eng != nil {
			engErr = eng.Close()
		}
		return errors.Join(engErr, p.Close(closeCtx))
	}
	return NewCatalog(p, eng), cleanup, nil
}

// NewServer builds an MCP Server populated from the shared tool definitions.
func NewServer(p *proxy.Proxy, eng *codeexec.Engine) *mcp.Server {
	s := newServer(newRootTracker())
	registerInto(&registrar{srv: s}, p, eng)
	return s
}

// Tools returns the catalog's tool descriptors in registration order.
func (c *Catalog) Tools() []CatalogTool {
	return slices.Clone(c.order)
}

// Has reports whether name is registered in the catalog.
func (c *Catalog) Has(name string) bool {
	_, ok := c.byName[name]
	return ok
}

// Instructions returns the server-level tool usage guidance shared across transports.
func (c *Catalog) Instructions() string {
	return serverInstructions
}

// Call validates rawArgs against name's JSON Schema and invokes the tool handler.
func (c *Catalog) Call(ctx context.Context, name string, rawArgs json.RawMessage) (*CallOutcome, error) {
	entry, ok := c.byName[name]
	if !ok {
		return nil, fmt.Errorf("unknown tool %q", name)
	}
	return entry.invoke(ctx, rawArgs), nil
}

func addTool[In any](r *registrar, tool *mcp.Tool, ann ToolAnnotations, execMode string, h func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, any, error)) {
	if r.srv != nil {
		mcp.AddTool(r.srv, tool, h)
	}
	if r.cat == nil {
		return
	}
	schema, err := jsonschema.For[In](nil)
	if err != nil {
		panic(fmt.Sprintf("mcpserver: schema for %s: %v", tool.Name, err))
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		panic(fmt.Sprintf("mcpserver: resolve schema for %s: %v", tool.Name, err))
	}
	var meta map[string]any
	if len(tool.Meta) > 0 {
		meta = maps.Clone(tool.Meta)
	}
	ct := CatalogTool{
		Name:          tool.Name,
		Description:   tool.Description,
		InputSchema:   schema,
		Annotations:   ann,
		ExecutionMode: execMode,
		Meta:          meta,
	}
	r.cat.order = append(r.cat.order, ct)
	r.cat.byName[tool.Name] = catalogEntry{
		tool: ct,
		invoke: func(ctx context.Context, rawArgs json.RawMessage) *CallOutcome {
			if len(rawArgs) == 0 {
				rawArgs = json.RawMessage(`{}`)
			}
			var rawMap map[string]any
			if err := json.Unmarshal(rawArgs, &rawMap); err != nil {
				return invalidArgsOutcome(fmt.Sprintf("%s: %v", tool.Name, err))
			}
			if rawMap == nil {
				return invalidArgsOutcome(fmt.Sprintf("%s: arguments must be a JSON object", tool.Name))
			}
			if err := resolved.Validate(rawMap); err != nil {
				return invalidArgsOutcome(fmt.Sprintf("%s: %v", tool.Name, err))
			}
			var in In
			if err := json.Unmarshal(rawArgs, &in); err != nil {
				return invalidArgsOutcome(fmt.Sprintf("%s: %v", tool.Name, err))
			}
			req := &mcp.CallToolRequest{
				Params: &mcp.CallToolParamsRaw{
					Name:      tool.Name,
					Arguments: rawArgs,
				},
			}
			res, _, err := h(ctx, req, in)
			if err != nil {
				return errorOutcome(ctx, err)
			}
			return resultOutcome(res)
		},
	}
}

func resultOutcome(res *mcp.CallToolResult) *CallOutcome {
	if res == nil {
		return &CallOutcome{Content: []ContentBlock{}}
	}
	blocks := make([]ContentBlock, 0, len(res.Content))
	var texts []string
	for _, item := range res.Content {
		switch c := item.(type) {
		case *mcp.TextContent:
			blocks = append(blocks, ContentBlock{Type: "text", Text: c.Text})
			if c.Text != "" {
				texts = append(texts, c.Text)
			}
		case *mcp.ImageContent:
			blocks = append(blocks, ContentBlock{
				Type:     "image",
				Data:     base64.StdEncoding.EncodeToString(c.Data),
				MimeType: c.MIMEType,
			})
		}
	}
	out := &CallOutcome{
		Content:           blocks,
		StructuredContent: res.StructuredContent,
		IsError:           res.IsError,
	}
	if res.IsError {
		msg := strings.Join(texts, "\n")
		if msg == "" {
			msg = "tool call failed"
			out.Content = []ContentBlock{{Type: "text", Text: msg}}
		}
		retryable := false
		out.Error = &ToolError{
			Code:      "tool_error",
			Message:   msg,
			Retryable: &retryable,
		}
	}
	return out
}

func invalidArgsOutcome(msg string) *CallOutcome {
	retryable := false
	return &CallOutcome{
		IsError: true,
		Content: []ContentBlock{{Type: "text", Text: msg}},
		Error: &ToolError{
			Code:      "invalid_arguments",
			Message:   msg,
			Retryable: &retryable,
		},
	}
}

func errorOutcome(ctx context.Context, err error) *CallOutcome {
	msg := err.Error()
	code := "tool_error"
	retryable := false

	var ia invalidArgsError
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, render.ErrStalled):
		code = "timeout"
		retryable = true
		if msg == "" {
			msg = "tool call timed out"
		}
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		code = "cancelled"
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			msg = cause.Error()
		}
		if msg == "" {
			msg = "tool call cancelled"
		}
	case errors.As(err, &ia) || errors.Is(err, sessiondocs.ErrNoSession):
		code = "invalid_arguments"
	case errors.Is(err, backend.ErrPathNotFound) || errors.Is(err, symbol.ErrNotFound) || errors.Is(err, codeexec.ErrNotFound) || errors.Is(err, os.ErrNotExist):
		code = "not_found"
	case errors.Is(err, os.ErrPermission):
		code = "permission_denied"
	}
	if msg == "" {
		msg = code
	}
	return &CallOutcome{
		IsError: true,
		Content: []ContentBlock{{Type: "text", Text: msg}},
		Error: &ToolError{
			Code:      code,
			Message:   msg,
			Retryable: &retryable,
		},
	}
}
