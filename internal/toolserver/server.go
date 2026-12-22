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
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yasyf/cc-context/internal/harness"
	"github.com/yasyf/cc-context/internal/mcpserver"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/version"
	"github.com/yasyf/cc-context/internal/workspace"
)

const (
	defaultWriteTimeout         = 5 * time.Second
	defaultUpgradeCheckInterval = 5 * time.Second
)

// Options configures a Server: its catalog, frame limits, timeouts and upgrade handling.
type Options struct {
	Name                 string
	Version              string
	Namespace            ToolNamespace
	DefaultExposure      string
	Catalog              *mcpserver.Catalog
	MaxFrameBytes        int
	DefaultTimeoutMS     int
	WriteTimeout         time.Duration
	UpgradeCheckInterval time.Duration
	Successor            func() string
}

// Server serves one tool catalog to every connected session over Agent Core Protocol v1.
type Server struct {
	name                 string
	version              string
	namespace            ToolNamespace
	defaultExposure      string
	maxFrameBytes        int
	defaultTimeoutMS     int
	writeTimeout         time.Duration
	upgradeCheckInterval time.Duration
	startedAt            time.Time
	successor            func() string

	catalogMu sync.RWMutex
	catalog   *mcpserver.Catalog

	connsMu  sync.Mutex
	conns    map[*clientConn]struct{}
	listener net.Listener
	draining bool
}

type clientConn struct {
	netConn  net.Conn
	writeMu  sync.Mutex
	notifyCh chan toolsChanged

	inflightMu sync.Mutex
	inflight   map[string]context.CancelCauseFunc
	draining   bool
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

func binarySuccessor(self, arg0 string) (func() string, error) {
	started, err := os.Stat(self)
	if err != nil {
		return nil, err
	}
	return func() string {
		installed, err := exec.LookPath(arg0)
		if err != nil {
			return ""
		}
		now, err := os.Stat(installed) //nolint:gosec
		if err != nil || os.SameFile(started, now) {
			return ""
		}
		return installed
	}, nil
}

// New returns a Server for opts that is ready to Serve.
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
	writeTimeout := opts.WriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = defaultWriteTimeout
	}
	upgradeInterval := opts.UpgradeCheckInterval
	if upgradeInterval <= 0 {
		upgradeInterval = defaultUpgradeCheckInterval
	}
	return &Server{
		name:                 name,
		version:              ver,
		namespace:            ns,
		defaultExposure:      exposure,
		maxFrameBytes:        maxFrame,
		defaultTimeoutMS:     timeoutMS,
		writeTimeout:         writeTimeout,
		upgradeCheckInterval: upgradeInterval,
		startedAt:            time.Now(),
		successor:            opts.Successor,
		catalog:              opts.Catalog,
		conns:                map[*clientConn]struct{}{},
	}
}

func (s *Server) currentCatalog() *mcpserver.Catalog {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.catalog
}

// SetCatalog swaps the served catalog and tells every connected session the tool list changed.
func (s *Server) SetCatalog(catalog *mcpserver.Catalog, reason string) {
	s.catalogMu.Lock()
	s.catalog = catalog
	s.catalogMu.Unlock()
	s.NotifyToolsChanged(reason)
}

func (s *Server) writePeer(cc *clientConn, v any, maxBytes int) error {
	err := writeFrame(cc.netConn, &cc.writeMu, v, maxBytes, s.writeTimeout)
	if err != nil && !errors.Is(err, errFrameTooLarge) {
		s.removeConn(cc)
		_ = cc.netConn.Close()
	}
	return err
}

// NotifyToolsChanged sends tools.changed with reason to every connected session.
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
		select {
		case cc.notifyCh <- msg:
		default:
			s.removeConn(cc)
			_ = cc.netConn.Close()
		}
	}
}

func (s *Server) isDraining() bool {
	s.connsMu.Lock()
	draining := s.draining
	s.connsMu.Unlock()
	return draining
}

func (s *Server) beginDrain(exclude *clientConn) {
	s.connsMu.Lock()
	if s.draining {
		s.connsMu.Unlock()
		return
	}
	s.draining = true
	ln := s.listener
	targets := make([]*clientConn, 0, len(s.conns))
	for cc := range s.conns {
		targets = append(targets, cc)
	}
	s.connsMu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	for _, cc := range targets {
		cc.markDraining(cc != exclude)
	}
}

func (s *Server) checkUpgrade(exclude *clientConn) bool {
	if s.isDraining() {
		return true
	}
	if s.successor == nil || s.successor() == "" {
		return false
	}
	s.beginDrain(exclude)
	return true
}

// Serve accepts sessions on ln until ctx ends or the binary is upgraded, then drains in-flight calls.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	s.connsMu.Lock()
	s.listener = ln
	alreadyDraining := s.draining
	s.connsMu.Unlock()
	if alreadyDraining {
		_ = ln.Close()
		return nil
	}
	defer func() {
		s.connsMu.Lock()
		if s.listener == ln {
			s.listener = nil
		}
		s.connsMu.Unlock()
	}()

	var wg sync.WaitGroup
	stopClose := context.AfterFunc(ctx, func() {
		_ = ln.Close()
		s.closeAllConns()
	})
	defer stopClose()

	watchCtx, cancelWatch := context.WithCancel(ctx)
	var watchWG sync.WaitGroup
	if s.successor != nil {
		watchWG.Add(1)
		go func() {
			defer watchWG.Done()
			ticker := time.NewTicker(s.upgradeCheckInterval)
			defer ticker.Stop()
			for {
				select {
				case <-watchCtx.Done():
					return
				case <-ticker.C:
					if s.checkUpgrade(nil) {
						return
					}
				}
			}
		}()
	}
	defer func() {
		cancelWatch()
		watchWG.Wait()
	}()

	for {
		netConn, err := ln.Accept()
		if err != nil {
			wg.Wait()
			if ctx.Err() != nil || s.isDraining() || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		cc := &clientConn{
			netConn:  netConn,
			notifyCh: make(chan toolsChanged, 16),
			inflight: map[string]context.CancelCauseFunc{},
		}
		if !s.addConn(cc) {
			_ = netConn.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.serveConn(ctx, cc)
		}()
	}
}

func (s *Server) addConn(cc *clientConn) bool {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	if s.draining {
		return false
	}
	s.conns[cc] = struct{}{}
	return true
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

func (cc *clientConn) markDraining(closeIfIdle bool) {
	cc.inflightMu.Lock()
	cc.draining = true
	idle := len(cc.inflight) == 0
	cc.inflightMu.Unlock()
	if closeIfIdle && idle {
		_ = cc.netConn.Close()
	}
}

func (cc *clientConn) closeIfDrained() {
	cc.inflightMu.Lock()
	shouldClose := cc.draining && len(cc.inflight) == 0
	cc.inflightMu.Unlock()
	if shouldClose {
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

func (cc *clientConn) registerInflight(id string, cancel context.CancelCauseFunc) (admitted, draining bool) {
	cc.inflightMu.Lock()
	defer cc.inflightMu.Unlock()
	if cc.closed || cc.draining {
		return false, cc.draining
	}
	if _, exists := cc.inflight[id]; exists {
		return false, false
	}
	cc.inflight[id] = cancel
	return true, false
}

func (cc *clientConn) finishInflight(id string) {
	cc.inflightMu.Lock()
	delete(cc.inflight, id)
	shouldClose := cc.draining && len(cc.inflight) == 0
	cc.inflightMu.Unlock()
	if shouldClose {
		_ = cc.netConn.Close()
	}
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

	callWG.Add(1)
	go func() {
		defer callWG.Done()
		for {
			select {
			case <-connCtx.Done():
				return
			case msg := <-cc.notifyCh:
				if err := s.writePeer(cc, msg, DefaultControlFrameBytes); err != nil {
					return
				}
			}
		}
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
	return s.writePeer(cc, protocolError{
		V:       ProtocolVersion,
		Type:    "error",
		ID:      id,
		Code:    code,
		Message: message,
		Details: details,
	}, DefaultControlFrameBytes)
}

func (s *Server) sendClosing(cc *clientConn, id string) {
	retryable := true
	_ = s.writePeer(cc, protocolError{
		V:         ProtocolVersion,
		Type:      "error",
		ID:        id,
		Code:      "session_closing",
		Message:   "daemon restarting for binary upgrade",
		Retryable: &retryable,
	}, DefaultControlFrameBytes)
	cc.closeIfDrained()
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
	_ = s.writePeer(cc, helloOK{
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
	_ = s.writePeer(cc, healthOK{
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
	if s.checkUpgrade(cc) {
		s.sendClosing(cc, req.ID)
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
	_ = s.writePeer(cc, ToolsListOK{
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
	if s.checkUpgrade(cc) {
		s.sendClosing(cc, req.ID)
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

	if req.Context.DeadlineUnixMS < 0 {
		_ = s.sendError(cc, req.ID, "invalid_request", "deadline_unix_ms must be non-negative", nil)
		return
	}
	deadline := time.Now().Add(time.Duration(s.defaultTimeoutMS) * time.Millisecond)
	if req.Context.DeadlineUnixMS > 0 {
		deadline = time.UnixMilli(req.Context.DeadlineUnixMS)
	}
	callCtx, cancelCause := context.WithCancelCause(connCtx)
	callCtx, deadlineCancel := context.WithDeadline(callCtx, deadline)
	admitted, draining := cc.registerInflight(req.ID, cancelCause)
	if !admitted {
		deadlineCancel()
		cancelCause(nil)
		if draining {
			s.sendClosing(cc, req.ID)
			return
		}
		_ = s.sendError(cc, req.ID, "invalid_request", fmt.Sprintf("duplicate in-flight request id %q", req.ID), nil)
		return
	}

	streamProgress := req.Context.StreamProgress == nil || *req.Context.StreamProgress

	callWG.Add(1)
	go func() {
		defer callWG.Done()
		defer cc.finishInflight(req.ID)
		defer func() {
			deadlineCancel()
			cancelCause(nil)
		}()

		runCtx := workspace.WithRoot(callCtx, req.Context.CWD)
		if env := buildCallEnv(req.Context.Env, req.Context.Harness, req.Context.SessionID); len(env) > 0 {
			runCtx = render.WithEnv(runCtx, env...)
		}

		var progressMu sync.Mutex
		completed := false
		if streamProgress {
			seq := 0
			runCtx = mcpserver.WithProgress(runCtx, func(p mcpserver.Progress) {
				progressMu.Lock()
				defer progressMu.Unlock()
				if completed || connCtx.Err() != nil {
					return
				}
				seq++
				_ = s.writePeer(cc, toolsProgress{
					V:        ProtocolVersion,
					Type:     "tools.progress",
					ID:       req.ID,
					Seq:      seq,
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
		progressMu.Lock()
		completed = true
		if connCtx.Err() == nil {
			if err := s.writePeer(cc, result, s.maxFrameBytes); errors.Is(err, errFrameTooLarge) {
				_ = s.sendError(cc, req.ID, "frame_too_large", fmt.Sprintf("tools.result exceeds %d byte limit", s.maxFrameBytes), nil)
			}
		}
		progressMu.Unlock()
	}()
}

func buildCallEnv(env map[string]string, callerHarness, sessionID string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys)+2)
	hasSession := false
	hasHarness := false
	for _, k := range keys {
		switch k {
		case harness.EnvClaudeSessionID, harness.EnvPiSessionID:
			hasSession = true
		case harness.EnvOverride:
			hasHarness = true
		}
		out = append(out, k+"="+env[k])
	}
	if !hasSession && sessionID != "" {
		out = append(out, sessionEnvKey(callerHarness)+"="+sessionID)
	}
	if !hasHarness {
		if mapped := mapCallHarness(callerHarness); mapped != "" {
			out = append(out, harness.EnvOverride+"="+mapped)
		}
	}
	return out
}

func sessionEnvKey(h string) string {
	if h == "pi" {
		return harness.EnvPiSessionID
	}
	return harness.EnvClaudeSessionID
}

func mapCallHarness(h string) string {
	switch h {
	case "claude-code":
		return string(harness.KindClaudeCode)
	case "codex":
		return string(harness.KindCodex)
	case "cursor-ide", "cursor-cli":
		return string(harness.KindCursorIDE)
	case "cursor-cloud":
		return string(harness.KindCursorCloud)
	case "pi":
		return string(harness.KindPi)
	default:
		return ""
	}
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

// ServeUDS listens on the Unix socket listenOpts names and serves ccx's catalog on it until ctx ends.
func ServeUDS(ctx context.Context, listenOpts ListenOptions) error {
	catalog, cleanup, err := mcpserver.OpenCatalog(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = cleanup(context.WithoutCancel(ctx)) }()

	var successor func() string
	if self, err := os.Executable(); err == nil {
		if succ, err := binarySuccessor(self, os.Args[0]); err == nil {
			successor = succ
		}
	}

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
		Successor:       successor,
	})
	return srv.Serve(ctx, ln)
}
