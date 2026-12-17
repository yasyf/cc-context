package codeexec

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yasyf/cc-context/internal/mcpclient"
	"github.com/yasyf/cc-context/internal/version"
)

type connectFunc func(ctx context.Context, spec ServerSpec) (*mcp.ClientSession, error)

type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range h.headers {
		clone.Header.Set(k, v)
	}
	return h.base.RoundTrip(clone)
}

func defaultConnect(ctx context.Context, spec ServerSpec) (*mcp.ClientSession, error) {
	if spec.URL != "" {
		client := mcp.NewClient(&mcp.Implementation{Name: "cc-context-codeexec", Version: version.String()}, nil)
		transport := &mcp.StreamableClientTransport{Endpoint: spec.URL}
		if len(spec.Headers) > 0 {
			transport.HTTPClient = &http.Client{
				Transport: headerRoundTripper{base: http.DefaultTransport, headers: spec.Headers},
			}
		}
		return client.Connect(ctx, transport, nil)
	}
	return mcpclient.ConnectWithEnv(ctx, "cc-context-codeexec", spec.Command, spec.Argv, spec.Env)
}

type lazyConn struct {
	spec      ServerSpec
	connectMu sync.Mutex

	mu      sync.Mutex
	session *mcp.ClientSession
	holds   int
	retired bool
}

func (lc *lazyConn) pin() {
	lc.mu.Lock()
	lc.holds++
	lc.mu.Unlock()
}

func (lc *lazyConn) getSession(ctx context.Context, connect connectFunc) (*mcp.ClientSession, error) {
	lc.mu.Lock()
	sess := lc.session
	lc.mu.Unlock()
	if sess != nil {
		return sess, nil
	}
	lc.connectMu.Lock()
	defer lc.connectMu.Unlock()
	lc.mu.Lock()
	sess = lc.session
	lc.mu.Unlock()
	if sess != nil {
		return sess, nil
	}
	sess, err := connect(context.WithoutCancel(ctx), lc.spec)
	if err != nil {
		return nil, fmt.Errorf("codeexec: connect %s: %w", lc.spec.Name, err)
	}
	lc.mu.Lock()
	lc.session = sess
	lc.mu.Unlock()
	return sess, nil
}

func (lc *lazyConn) release() error {
	lc.mu.Lock()
	lc.holds--
	var sess *mcp.ClientSession
	if lc.retired && lc.holds == 0 {
		sess = lc.session
		lc.session = nil
	}
	lc.mu.Unlock()
	if sess != nil {
		return sess.Close()
	}
	return nil
}

func (lc *lazyConn) retire() error {
	lc.mu.Lock()
	lc.retired = true
	var sess *mcp.ClientSession
	if lc.holds == 0 {
		sess = lc.session
		lc.session = nil
	}
	lc.mu.Unlock()
	if sess != nil {
		return sess.Close()
	}
	return nil
}

func retireAll(conns []*lazyConn) error {
	errs := make([]error, 0, len(conns))
	for _, lc := range conns {
		errs = append(errs, lc.retire())
	}
	return errors.Join(errs...)
}

const maxReflectorScopes = 32

type scopePool struct {
	conns    map[string]*lazyConn
	lastUsed time.Time
}

// Reflector turns a catalog's tools into sandbox host functions, keying
// resident sessions by effective caller context and retiring unused ones only
// after their last borrower releases them.
type Reflector struct {
	connect connectFunc
	prewarm sync.WaitGroup

	mu     sync.Mutex
	scopes map[string]*scopePool
	tools  []ToolInfo
}

// NewReflector returns a Reflector with no sessions and no catalog yet.
func NewReflector(connect connectFunc) *Reflector {
	return &Reflector{
		connect: connect,
		scopes:  map[string]*scopePool{},
	}
}

type reflectSnapshot struct {
	reflector *Reflector
	tools     []ToolInfo
	conns     map[string]*lazyConn

	releaseMu sync.Mutex
	released  bool
}

func (r *Reflector) applyCatalogLocked(scopeKey string, cat *Catalog, pinAll bool) ([]ToolInfo, map[string]*lazyConn, []*lazyConn) {
	pool, ok := r.scopes[scopeKey]
	if !ok {
		pool = &scopePool{conns: map[string]*lazyConn{}}
		r.scopes[scopeKey] = pool
	}
	pool.lastUsed = time.Now()

	next := make(map[string]*lazyConn, len(cat.Servers))
	var tools []ToolInfo
	for _, sc := range cat.Servers {
		lc, exists := pool.conns[sc.Spec.Name]
		if !exists || lc.spec.commandLine() != sc.Spec.commandLine() {
			lc = &lazyConn{spec: sc.Spec}
		}
		if pinAll {
			lc.pin()
		}
		next[sc.Spec.Name] = lc
		tools = append(tools, sc.Tools...)
	}

	var retired []*lazyConn
	for name, lc := range pool.conns {
		if next[name] != lc {
			retired = append(retired, lc)
		}
	}
	pool.conns = next

	if len(r.scopes) > maxReflectorScopes {
		var oldestKey string
		var oldestTime time.Time
		for k, candidate := range r.scopes {
			if k == scopeKey {
				continue
			}
			if oldestKey == "" || candidate.lastUsed.Before(oldestTime) {
				oldestKey = k
				oldestTime = candidate.lastUsed
			}
		}
		if oldestKey != "" {
			for _, lc := range r.scopes[oldestKey].conns {
				retired = append(retired, lc)
			}
			delete(r.scopes, oldestKey)
		}
	}

	return tools, next, retired
}

func (r *Reflector) snapshot(ctx context.Context, cat *Catalog) (*reflectSnapshot, error) {
	scopeKey := connectionScope(ctx)
	r.mu.Lock()
	tools, conns, retired := r.applyCatalogLocked(scopeKey, cat, true)
	r.mu.Unlock()
	err := retireAll(retired)
	return &reflectSnapshot{
		reflector: r,
		tools:     tools,
		conns:     conns,
	}, err
}

func (s *reflectSnapshot) Funcs() map[string]HostFunc {
	funcs := make(map[string]HostFunc, len(s.tools))
	for _, t := range s.tools {
		lc := s.conns[t.Server]
		funcs[t.FuncName] = func(ctx context.Context, call Call) (any, error) {
			if len(call.Args) > 0 {
				return nil, fmt.Errorf("codeexec: %s takes keyword arguments only — call it as %s(%s)", t.FuncName, t.FuncName, kwargHint(t.Params))
			}
			if lc == nil {
				return nil, fmt.Errorf("codeexec: no reflected server %q", t.Server)
			}
			lc.pin()
			defer func() { _ = lc.release() }()
			return callOnConn(ctx, lc, s.reflector.connect, t, call)
		}
	}
	return funcs
}

func (s *reflectSnapshot) Prewarm(ctx context.Context, servers []string) {
	for _, name := range servers {
		lc, ok := s.conns[name]
		if !ok {
			continue
		}
		lc.pin()
		s.reflector.prewarm.Add(1)
		go func(conn *lazyConn) {
			defer s.reflector.prewarm.Done()
			defer func() { _ = conn.release() }()
			_, _ = conn.getSession(ctx, s.reflector.connect)
		}(lc)
	}
}

func (s *reflectSnapshot) Sigs() []ToolSig {
	return sigsFor(s.tools)
}

func (s *reflectSnapshot) FuncServers() map[string]string {
	return funcServersFor(s.tools)
}

func (s *reflectSnapshot) Release() error {
	s.releaseMu.Lock()
	if s.released {
		s.releaseMu.Unlock()
		return nil
	}
	s.released = true
	s.releaseMu.Unlock()

	errs := make([]error, 0, len(s.conns))
	for _, lc := range s.conns {
		errs = append(errs, lc.release())
	}
	return errors.Join(errs...)
}

// SetCatalog swaps in cat's tool surface on the default scope, retiring any
// dropped or changed servers once their active borrowers release them.
func (r *Reflector) SetCatalog(cat *Catalog) error {
	r.mu.Lock()
	tools, _, retired := r.applyCatalogLocked("", cat, false)
	r.tools = tools
	r.mu.Unlock()
	return retireAll(retired)
}

// Funcs returns one host function per catalog tool on the default scope.
func (r *Reflector) Funcs() map[string]HostFunc {
	r.mu.Lock()
	tools := append([]ToolInfo(nil), r.tools...)
	r.mu.Unlock()
	funcs := make(map[string]HostFunc, len(tools))
	for _, t := range tools {
		funcs[t.FuncName] = r.hostFunc(t)
	}
	return funcs
}

func (r *Reflector) borrowDefault(server string) (*lazyConn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pool := r.scopes[""]
	if pool == nil {
		return nil, fmt.Errorf("codeexec: no reflected server %q", server)
	}
	lc, ok := pool.conns[server]
	if !ok {
		return nil, fmt.Errorf("codeexec: no reflected server %q", server)
	}
	lc.pin()
	return lc, nil
}

func (r *Reflector) hostFunc(t ToolInfo) HostFunc {
	return func(ctx context.Context, call Call) (any, error) {
		if len(call.Args) > 0 {
			return nil, fmt.Errorf("codeexec: %s takes keyword arguments only — call it as %s(%s)", t.FuncName, t.FuncName, kwargHint(t.Params))
		}
		lc, err := r.borrowDefault(t.Server)
		if err != nil {
			return nil, err
		}
		defer func() { _ = lc.release() }()
		return callOnConn(ctx, lc, r.connect, t, call)
	}
}

func callOnConn(ctx context.Context, lc *lazyConn, connect connectFunc, t ToolInfo, call Call) (any, error) {
	session, err := lc.getSession(ctx, connect)
	if err != nil {
		return nil, err
	}
	args := make(map[string]any, len(call.Kwargs))
	for k, v := range call.Kwargs {
		args[k] = native(v)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: t.Tool, Arguments: args})
	if err != nil {
		return nil, fmt.Errorf("codeexec: %s: call %q on %s: %w", t.FuncName, t.Tool, t.Server, err)
	}
	text := mcpclient.TextOf(res)
	if res.IsError {
		return nil, fmt.Errorf("codeexec: %s: tool %q on %s failed: %s", t.FuncName, t.Tool, t.Server, text)
	}
	return text, nil
}

// Prewarm opens sessions for the named servers on the default scope concurrently.
func (r *Reflector) Prewarm(ctx context.Context, servers []string) {
	for _, name := range servers {
		lc, err := r.borrowDefault(name)
		if err != nil {
			continue
		}
		r.prewarm.Add(1)
		go func(conn *lazyConn) {
			defer r.prewarm.Done()
			defer func() { _ = conn.release() }()
			_, _ = conn.getSession(ctx, r.connect)
		}(lc)
	}
}

// Sigs renders the default-scope catalog tools for the Preamble.
func (r *Reflector) Sigs() []ToolSig {
	r.mu.Lock()
	tools := append([]ToolInfo(nil), r.tools...)
	r.mu.Unlock()
	return sigsFor(tools)
}

// FuncServers maps every default-scope reflected function name to its server name.
func (r *Reflector) FuncServers() map[string]string {
	r.mu.Lock()
	tools := append([]ToolInfo(nil), r.tools...)
	r.mu.Unlock()
	return funcServersFor(tools)
}

func sigsFor(tools []ToolInfo) []ToolSig {
	sigs := make([]ToolSig, len(tools))
	for i, t := range tools {
		sig := fmt.Sprintf("%s(%s)", t.FuncName, kwargHint(t.Params))
		if !t.ReadOnly {
			sig += " [writes]"
		}
		summary := t.Summary
		if summary == "" {
			summary = t.Tool
		}
		sigs[i] = ToolSig{Name: t.FuncName, Signature: sig, Summary: fmt.Sprintf("[%s] %s", t.Server, summary)}
	}
	return sigs
}

func funcServersFor(tools []ToolInfo) map[string]string {
	m := make(map[string]string, len(tools))
	for _, t := range tools {
		m[t.FuncName] = t.Server
	}
	return m
}

// Close waits out in-flight pre-warms and retires every open session across all scopes.
func (r *Reflector) Close() error {
	r.prewarm.Wait()
	r.mu.Lock()
	var retired []*lazyConn
	for _, pool := range r.scopes {
		for _, lc := range pool.conns {
			retired = append(retired, lc)
		}
	}
	r.scopes = map[string]*scopePool{}
	r.tools = nil
	r.mu.Unlock()
	return retireAll(retired)
}

func kwargHint(params []string) string {
	hints := make([]string, len(params))
	for i, p := range params {
		hints[i] = p + "=..."
	}
	return strings.Join(hints, ", ")
}
