package toolserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yasyf/cc-context/internal/mcpserver"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/version"
	"github.com/yasyf/cc-context/internal/workspace"
)

// Options configures a protocol v1 tool daemon Server.
type Options struct {
	Name             string
	Version          string
	Namespace        ToolNamespace
	DefaultExposure  string
	Catalog          *mcpserver.Catalog
	MaxFrameBytes    int
	DefaultTimeoutMS int
	Successor        func() string
}

// Server handles Agent Core Protocol v1 connections over a listener.
type Server struct {
	name             string
	version          string
	namespace        ToolNamespace
	defaultExposure  string
	maxFrameBytes    int
	defaultTimeoutMS int
	startedAt        time.Time
	successor        func() string

	catalogMu     sync.RWMutex
	catalog       *mcpserver.Catalog
	lastSuccessor string

	connsMu sync.Mutex
	conns   map[*clientConn]struct{}
}

type clientConn struct {
	netConn net.Conn
	writeMu sync.Mutex

	inflightMu sync.Mutex
	inflight   map[string]context.CancelCauseFunc
	closed     bool
}

type cancelError struct {
	reason string
}

func (e cancelError) Error() string {
	if e.reason != "" {
		return "tool call cancelled: " + e.reason
	}
	return "tool call cancelled"
}

type slowProgressWriter struct {
	ctx context.Context
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *slowProgressWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimSpace(string(data[:idx]))
		w.buf.Next(idx + 1)
		if line != "" {
			mcpserver.ReportProgress(w.ctx, mcpserver.Progress{Message: line})
		}
	}
	return len(p), nil
}

// New constructs a Server with defaults suitable for ccx's tool daemon.
func New(opts Options) *Server {
	name := opts.Name
	if name == "" {
		name = "cc-context"
	}
	ver := opts.Version
	if ver == "" {
		ver = version.String()
	}
	ns := opts.Namespace
	if ns.Name == "" {
		ns.Name = name
	}
	if ns.Instructions == "" && opts.Catalog != nil {
		ns.Instructions = opts.Catalog.Instructions()
	}
	exposure := opts.DefaultExposure
	if exposure == "" {
		exposure = "direct"
	}
	maxFrame := opts.MaxFrameBytes
	if maxFrame < 1024 {
		maxFrame = DefaultMaxFrameBytes
	}
	timeoutMS := opts.DefaultTimeoutMS
	if timeoutMS < 1 {
		timeoutMS = DefaultTimeoutMS
	}
	return &Server{
		name:             name,
		version:          ver,
		namespace:        ns,
		defaultExposure:  exposure,
		maxFrameBytes:    maxFrame,
		defaultTimeoutMS: timeoutMS,
		startedAt:        time.Now(),
		successor:        opts.Successor,
		catalog:          opts.Catalog,
		conns:            map[*clientConn]struct{}{},
	}
}

func (s *Server) currentCatalog() *mcpserver.Catalog {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.catalog
}

// SetCatalog swaps the active tool catalog and notifies all connected clients.
func (s *Server) SetCatalog(catalog *mcpserver.Catalog, reason string) {
	s.catalogMu.Lock()
	s.catalog = catalog
	s.catalogMu.Unlock()
	s.NotifyToolsChanged(reason)
}

// NotifyToolsChanged broadcasts a tools.changed notification to all connected clients.
func (s *Server) NotifyToolsChanged(reason string) {
	msg := toolsChanged{
		V:      ProtocolVersion,
		Type:   "tools.changed",
		Reason: reason,
	}
	s.connsMu.Lock()
	targets := make([]*clientConn, 0, len(s.conns))
	for cc := range s.conns {
		targets = append(targets, cc)
	}
	s.connsMu.Unlock()
	for _, cc := range targets {
		_ = writeFrame(cc.netConn, &cc.writeMu, msg, DefaultControlFrameBytes)
	}
}

func (s *Server) checkSuccessorUpgrade() {
	if s.successor == nil {
		return
	}
	installed := s.successor()
	if installed == "" {
		return
	}
	s.catalogMu.Lock()
	changed := installed != s.lastSuccessor
	if changed {
		s.lastSuccessor = installed
	}
	s.catalogMu.Unlock()
	if changed {
		s.NotifyToolsChanged("binary_upgraded")
	}
}

// Serve accepts connections on ln until ctx is cancelled or ln closes.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	var wg sync.WaitGroup
	stopClose := context.AfterFunc(ctx, func() {
		_ = ln.Close()
		s.closeAllConns()
	})
	defer stopClose()

	for {
		netConn, err := ln.Accept()
		if err != nil {
			wg.Wait()
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		cc := &clientConn{
			netConn:  netConn,
			inflight: map[string]context.CancelCauseFunc{},
		}
		s.addConn(cc)
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.serveConn(ctx, cc)
		}()
	}
}

func (s *Server) addConn(cc *clientConn) {
	s.connsMu.Lock()
	s.conns[cc] = struct{}{}
	s.connsMu.Unlock()
}

func (s *Server) removeConn(cc *clientConn) {
	s.connsMu.Lock()
	delete(s.conns, cc)
	s.connsMu.Unlock()
}

func (s *Server) closeAllConns() {
	s.connsMu.Lock()
	targets := make([]*clientConn, 0, len(s.conns))
	for cc := range s.conns {
		targets = append(targets, cc)
	}
	s.connsMu.Unlock()
	for _, cc := range targets {
		_ = cc.netConn.Close()
	}
}

func (cc *clientConn) cancelAll() {
	cc.inflightMu.Lock()
	cc.closed = true
	cancels := make([]context.CancelCauseFunc, 0, len(cc.inflight))
	for id, cancel := range cc.inflight {
		cancels = append(cancels, cancel)
		delete(cc.inflight, id)
	}
	cc.inflightMu.Unlock()
	for _, cancel := range cancels {
		cancel(errors.New("connection closed"))
	}
}

func (cc *clientConn) registerInflight(id string, cancel context.CancelCauseFunc) bool {
	cc.inflightMu.Lock()
	defer cc.inflightMu.Unlock()
	if cc.closed {
		return false
	}
	if _, exists := cc.inflight[id]; exists {
		return false
	}
	cc.inflight[id] = cancel
	return true
}

func (cc *clientConn) finishInflight(id string) {
	cc.inflightMu.Lock()
	delete(cc.inflight, id)
	cc.inflightMu.Unlock()
}

func (cc *clientConn) cancelInflight(id, reason string) {
	cc.inflightMu.Lock()
	cancel := cc.inflight[id]
	cc.inflightMu.Unlock()
	if cancel != nil {
		cancel(cancelError{reason: reason})
	}
}

func (s *Server) serveConn(parentCtx context.Context, cc *clientConn) {
	connCtx, cancelConn := context.WithCancel(parentCtx)
	var callWG sync.WaitGroup
	defer func() {
		cancelConn()
		cc.cancelAll()
		s.removeConn(cc)
		_ = cc.netConn.Close()
		callWG.Wait()
	}()

	reader := bufio.NewReaderSize(cc.netConn, 64*1024)
	for {
		line, err := readLine(reader, s.maxFrameBytes)
		if err != nil {
			if errors.Is(err, errFrameTooLarge) {
				_ = s.sendError(cc, "", "frame_too_large", fmt.Sprintf("frame exceeds %d byte limit", s.maxFrameBytes), nil)
			}
			return
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var env envelope
		if err := json.Unmarshal(line, &env); err != nil {
			_ = s.sendError(cc, "", "invalid_json", err.Error(), nil)
			continue
		}
		if env.Type == "hello" {
			if len(line) > DefaultControlFrameBytes {
				_ = s.sendError(cc, env.ID, "frame_too_large", "hello frame exceeds 64 KiB limit", nil)
				return
			}
			if closeAfter := s.handleHello(cc, line, env); closeAfter {
				return
			}
			continue
		}
		if env.V == nil || *env.V != ProtocolVersion {
			_ = s.sendError(cc, env.ID, "unsupported_version", "only protocol v1 is supported", unsupportedVersionDetails())
			continue
		}
		switch env.Type {
		case "health.ping":
			if len(line) > DefaultControlFrameBytes {
				_ = s.sendError(cc, env.ID, "frame_too_large", "health.ping frame exceeds 64 KiB limit", nil)
				return
			}
			s.handleHealthPing(cc, line)
		case "tools.list":
			if len(line) > DefaultControlFrameBytes {
				_ = s.sendError(cc, env.ID, "frame_too_large", "tools.list frame exceeds 64 KiB limit", nil)
				return
			}
			s.handleToolsList(cc, line)
		case "tools.call":
			s.handleToolsCall(connCtx, cc, line, &callWG)
		case "tools.cancel":
			if len(line) > DefaultControlFrameBytes {
				_ = s.sendError(cc, "", "frame_too_large", "tools.cancel frame exceeds 64 KiB limit", nil)
				return
			}
			s.handleToolsCancel(cc, line)
		default:
			_ = s.sendError(cc, env.ID, "unknown_type", fmt.Sprintf("unknown message type %q", env.Type), nil)
		}
	}
}

func unsupportedVersionDetails() map[string]any {
	return map[string]any{
		"supported_min_v": ProtocolVersion,
		"supported_max_v": ProtocolVersion,
	}
}

func (s *Server) sendError(cc *clientConn, id, code, message string, details map[string]any) error {
	return writeFrame(cc.netConn, &cc.writeMu, protocolError{
		V:       ProtocolVersion,
		Type:    "error",
		ID:      id,
		Code:    code,
		Message: message,
		Details: details,
	}, DefaultControlFrameBytes)
}

func (s *Server) handleHello(cc *clientConn, line []byte, env envelope) bool {
	var req helloRequest
	if err := decodeStrict(line, &req); err != nil {
		_ = s.sendError(cc, env.ID, "invalid_request", err.Error(), nil)
		return false
	}
	if req.ID == "" || req.MinV < 1 || req.MaxV < req.MinV || req.Client.Name == "" || req.Client.Version == "" || req.Client.PID < 1 {
		_ = s.sendError(cc, req.ID, "invalid_request", "hello requires id, valid min_v/max_v, and client name/version/pid", nil)
		return false
	}
	if req.Client.Harness != "" && !isValidHarness(req.Client.Harness) {
		_ = s.sendError(cc, req.ID, "invalid_request", fmt.Sprintf("invalid harness %q", req.Client.Harness), nil)
		return false
	}
	if ProtocolVersion < req.MinV || ProtocolVersion > req.MaxV || req.V != ProtocolVersion {
		_ = s.sendError(cc, req.ID, "unsupported_version", fmt.Sprintf("server supports protocol v%d; client requested [%d, %d]", ProtocolVersion, req.MinV, req.MaxV), unsupportedVersionDetails())
		return true
	}
	catalog := s.currentCatalog()
	instr := s.namespace.Instructions
	if instr == "" && catalog != nil {
		instr = catalog.Instructions()
	}
	_ = writeFrame(cc.netConn, &cc.writeMu, helloOK{
		V:         ProtocolVersion,
		Type:      "hello.ok",
		ID:        req.ID,
		SelectedV: ProtocolVersion,
		Server: helloServer{
			Name:         s.name,
			Version:      s.version,
			PID:          os.Getpid(),
			Role:         "tool_daemon",
			Instructions: instr,
		},
		Capabilities: []string{"streaming", "cancel", "structured_content", "tools_changed"},
		Limits: &helloLimits{
			MaxFrameBytes:    s.maxFrameBytes,
			DefaultTimeoutMS: s.defaultTimeoutMS,
		},
	}, DefaultControlFrameBytes)
	return false
}

func (s *Server) handleHealthPing(cc *clientConn, line []byte) {
	var req healthPing
	if err := decodeStrict(line, &req); err != nil {
		_ = s.sendError(cc, req.ID, "invalid_request", err.Error(), nil)
		return
	}
	if req.ID == "" {
		_ = s.sendError(cc, "", "invalid_request", "health.ping requires id", nil)
		return
	}
	_ = writeFrame(cc.netConn, &cc.writeMu, healthOK{
		V:        ProtocolVersion,
		Type:     "health.ok",
		ID:       req.ID,
		OK:       true,
		PID:      os.Getpid(),
		UptimeMS: time.Since(s.startedAt).Milliseconds(),
	}, DefaultControlFrameBytes)
}

func (s *Server) handleToolsList(cc *clientConn, line []byte) {
	var req toolsListRequest
	if err := decodeStrict(line, &req); err != nil {
		_ = s.sendError(cc, req.ID, "invalid_request", err.Error(), nil)
		return
	}
	if req.ID == "" {
		_ = s.sendError(cc, "", "invalid_request", "tools.list requires id", nil)
		return
	}
	catalog := s.currentCatalog()
	catTools := catalog.Tools()
	descriptors := make([]ToolDescriptor, len(catTools))
	for i, ct := range catTools {
		ann := ct.Annotations
		var meta map[string]any
		if len(ct.Meta) > 0 {
			meta = maps.Clone(ct.Meta)
		}
		descriptors[i] = ToolDescriptor{
			Name:          ct.Name,
			Description:   ct.Description,
			InputSchema:   ct.InputSchema,
			Annotations:   &ann,
			Exposure:      s.defaultExposure,
			ExecutionMode: ct.ExecutionMode,
			Meta:          meta,
		}
	}
	ns := s.namespace
	if ns.Instructions == "" {
		ns.Instructions = catalog.Instructions()
	}
	_ = writeFrame(cc.netConn, &cc.writeMu, ToolsListOK{
		V:         ProtocolVersion,
		Type:      "tools.list.ok",
		ID:        req.ID,
		Namespace: ns,
		Tools:     descriptors,
	}, s.maxFrameBytes)
}

func (s *Server) handleToolsCancel(cc *clientConn, line []byte) {
	var req toolsCancel
	if err := decodeStrict(line, &req); err != nil {
		_ = s.sendError(cc, "", "invalid_request", err.Error(), nil)
		return
	}
	if req.TargetID == "" {
		_ = s.sendError(cc, "", "invalid_request", "tools.cancel requires target_id", nil)
		return
	}
	cc.cancelInflight(req.TargetID, req.Reason)
}

func (s *Server) handleToolsCall(connCtx context.Context, cc *clientConn, line []byte, callWG *sync.WaitGroup) {
	var req toolsCallRequest
	if err := decodeStrict(line, &req); err != nil {
		_ = s.sendError(cc, req.ID, "invalid_request", err.Error(), nil)
		return
	}
	if req.ID == "" || req.Name == "" {
		_ = s.sendError(cc, req.ID, "invalid_request", "tools.call requires id and name", nil)
		return
	}
	trimmedArgs := bytes.TrimSpace(req.Arguments)
	if len(trimmedArgs) == 0 || trimmedArgs[0] != '{' {
		_ = s.sendError(cc, req.ID, "invalid_request", "tools.call requires arguments object", nil)
		return
	}
	if !isValidHarness(req.Context.Harness) || req.Context.SessionID == "" || req.Context.CWD == "" {
		_ = s.sendError(cc, req.ID, "invalid_request", "tools.call context requires valid harness, session_id, and cwd", nil)
		return
	}
	catalog := s.currentCatalog()
	if !catalog.Has(req.Name) {
		_ = s.sendError(cc, req.ID, "unknown_tool", fmt.Sprintf("unknown tool %q", req.Name), nil)
		return
	}

	callCtx, cancelCause := context.WithCancelCause(connCtx)
	var deadlineCancel context.CancelFunc
	if req.Context.DeadlineUnixMS > 0 {
		callCtx, deadlineCancel = context.WithDeadline(callCtx, time.UnixMilli(req.Context.DeadlineUnixMS))
	}
	if !cc.registerInflight(req.ID, cancelCause) {
		if deadlineCancel != nil {
			deadlineCancel()
		}
		cancelCause(nil)
		_ = s.sendError(cc, req.ID, "invalid_request", fmt.Sprintf("duplicate in-flight request id %q", req.ID), nil)
		return
	}

	streamProgress := req.Context.StreamProgress == nil || *req.Context.StreamProgress

	callWG.Add(1)
	go func() {
		defer callWG.Done()
		defer cc.finishInflight(req.ID)
		defer func() {
			if deadlineCancel != nil {
				deadlineCancel()
			}
			cancelCause(nil)
		}()

		s.checkSuccessorUpgrade()

		runCtx := workspace.WithRoot(callCtx, req.Context.CWD)
		if env := buildCallEnv(req.Context.Env, req.Context.SessionID); len(env) > 0 {
			runCtx = render.WithEnv(runCtx, env...)
		}
		if streamProgress {
			var seq atomic.Int64
			runCtx = mcpserver.WithProgress(runCtx, func(p mcpserver.Progress) {
				if connCtx.Err() != nil {
					return
				}
				n := int(seq.Add(1))
				_ = writeFrame(cc.netConn, &cc.writeMu, toolsProgress{
					V:        ProtocolVersion,
					Type:     "tools.progress",
					ID:       req.ID,
					Seq:      n,
					Message:  p.Message,
					Progress: p.Progress,
					Total:    p.Total,
					Content:  p.Content,
					Details:  p.Details,
				}, DefaultProgressFrameBytes)
			})
			runCtx = render.WithSlowWriter(runCtx, &slowProgressWriter{ctx: runCtx})
		} else {
			runCtx = render.WithSlowWriter(runCtx, io.Discard)
		}

		start := time.Now()
		var outcome *mcpserver.CallOutcome
		if err := callCtx.Err(); err != nil {
			outcome = mapContextError(callCtx, err)
		} else {
			outcome, _ = catalog.Call(runCtx, req.Name, trimmedArgs)
			if err := callCtx.Err(); err != nil && (outcome == nil || !outcome.IsError || outcome.Error == nil || (outcome.Error.Code != "cancelled" && outcome.Error.Code != "timeout")) {
				outcome = mapContextError(callCtx, err)
			}
		}
		elapsedMS := float64(time.Since(start).Microseconds()) / 1000.0

		if connCtx.Err() != nil {
			return
		}

		result := ToolsResult{
			V:         ProtocolVersion,
			Type:      "tools.result",
			ID:        req.ID,
			IsError:   outcome.IsError,
			Content:   outcome.Content,
			ElapsedMS: elapsedMS,
		}
		if result.Content == nil {
			result.Content = []mcpserver.ContentBlock{}
		}
		if outcome.StructuredContent != nil {
			result.StructuredContent = outcome.StructuredContent
		}
		if outcome.IsError {
			result.Error = outcome.Error
		}
		if err := writeFrame(cc.netConn, &cc.writeMu, result, s.maxFrameBytes); errors.Is(err, errFrameTooLarge) {
			_ = s.sendError(cc, req.ID, "frame_too_large", fmt.Sprintf("tools.result exceeds %d byte limit", s.maxFrameBytes), nil)
		}
	}()
}

func buildCallEnv(env map[string]string, sessionID string) []string {
	keys := make([]string, 0, len(env)+1)
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys)+1)
	hasSession := false
	for _, k := range keys {
		if k == "CLAUDE_CODE_SESSION_ID" {
			hasSession = true
		}
		out = append(out, k+"="+env[k])
	}
	if !hasSession && sessionID != "" {
		out = append(out, "CLAUDE_CODE_SESSION_ID="+sessionID)
	}
	return out
}

func mapContextError(ctx context.Context, err error) *mcpserver.CallOutcome {
	if errors.Is(err, context.DeadlineExceeded) {
		retryable := true
		msg := "tool call timed out"
		return &mcpserver.CallOutcome{
			IsError: true,
			Content: []mcpserver.ContentBlock{{Type: "text", Text: msg}},
			Error: &mcpserver.ToolError{
				Code:      "timeout",
				Message:   msg,
				Retryable: &retryable,
			},
		}
	}
	retryable := false
	msg := "tool call cancelled"
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		msg = cause.Error()
	}
	return &mcpserver.CallOutcome{
		IsError: true,
		Content: []mcpserver.ContentBlock{{Type: "text", Text: msg}},
		Error: &mcpserver.ToolError{
			Code:      "cancelled",
			Message:   msg,
			Retryable: &retryable,
		},
	}
}

// ServeUDS opens ccx's shared tool catalog, binds listenOpts, and serves Agent Core
// Protocol v1 requests until ctx is cancelled.
func ServeUDS(ctx context.Context, listenOpts ListenOptions) error {
	catalog, cleanup, err := mcpserver.OpenCatalog(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = cleanup(context.WithoutCancel(ctx)) }()

	if listenOpts.Name == "" {
		listenOpts.Name = "ccx"
	}
	if listenOpts.Version == "" {
		listenOpts.Version = version.String()
	}

	ln, err := Listen(listenOpts)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()

	srv := New(Options{
		Name:    "cc-context",
		Version: listenOpts.Version,
		Namespace: ToolNamespace{
			Name:        "cc-context",
			Aliases:     []string{"cc_context", "ccx"},
			Description: "Token-bounded codebase search, symbol lookup, file outlines, targeted reads and edits, repo overview, VCS diffs, PR views, and web reads.",
		},
		DefaultExposure: "direct",
		Catalog:         catalog,
	})
	return srv.Serve(ctx, ln)
}
