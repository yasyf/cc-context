package codeexec

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yasyf/cc-context/internal/render"
)

type probeState struct {
	mu       sync.Mutex
	failedAt time.Time
	failErr  error
}

// Engine wires the sandbox runtime to the ccx builtins plus every reflected
// MCP tool, resolving tool catalogs through a CatalogStore.
type Engine struct {
	caller      Caller
	store       CatalogStore
	inventories InventoryStore
	discover    func(context.Context) (Inventory, error)
	connect     connectFunc
	reflector   *Reflector
	now         func() time.Time

	mu     sync.Mutex
	probes map[string]*probeState
}

// Option configures an Engine's seams; defaults are the live Discover probe
// and the transport-appropriate connect.
type Option func(*Engine)

// WithDiscover replaces the live `claude mcp list` probe.
func WithDiscover(fn func(context.Context) (Inventory, error)) Option {
	return func(e *Engine) { e.discover = fn }
}

// WithConnect replaces the per-spec transport dialer.
func WithConnect(fn func(context.Context, ServerSpec) (*mcp.ClientSession, error)) Option {
	return func(e *Engine) { e.connect = fn }
}

// WithInventoryStore replaces the in-memory inventory cache; the CLI passes a
// disk store so a warm cache skips the probe across process boundaries.
func WithInventoryStore(s InventoryStore) Option {
	return func(e *Engine) { e.inventories = s }
}

// NewEngine builds an Engine over caller's ccx ops and store's catalog cache.
func NewEngine(caller Caller, store CatalogStore, opts ...Option) *Engine {
	e := &Engine{
		caller:      caller,
		store:       store,
		inventories: NewMemoryInventoryStore(),
		discover:    Discover,
		connect:     defaultConnect,
		now:         time.Now,
		probes:      map[string]*probeState{},
	}
	for _, opt := range opts {
		opt(e)
	}
	e.reflector = NewReflector(e.connect)
	return e
}

// Exec runs script in the sandbox against the ccx builtins plus every
// reflected tool, returning the budget-capped output and the notes accumulated
// while resolving the reflected surface.
func (e *Engine) Exec(ctx context.Context, script string, budget int) (string, []string, error) {
	snap, notes, err := e.resolve(ctx, script)
	if err != nil {
		return "", notes, err
	}
	if snap != nil {
		defer func() { _ = snap.Release() }()
	}
	funcs := e.builtins()
	if snap != nil {
		snap.Prewarm(ctx, referenced(script, snap.FuncServers()))
		var collisions []string
		funcs, collisions = merge(funcs, snap.Funcs())
		notes = append(notes, collisions...)
	}
	out, err := NewRuntime(funcs).Run(ctx, script, budget)
	return out, notes, err
}

// Tools renders the full sandbox preamble — builtin plus reflected signatures
// — and the notes explaining every skipped or degraded server.
func (e *Engine) Tools(ctx context.Context) (string, []string, error) {
	snap, notes, err := e.resolve(ctx, "")
	if err != nil {
		return "", notes, err
	}
	if snap != nil {
		defer func() { _ = snap.Release() }()
	}
	var sigs []ToolSig
	if snap != nil {
		sigs = snap.Sigs()
	}
	return Preamble(sigs), notes, nil
}

// Close tears down every reflected session.
func (e *Engine) Close() error { return e.reflector.Close() }

func (e *Engine) probeStateFor(key string) *probeState {
	e.mu.Lock()
	defer e.mu.Unlock()
	state, ok := e.probes[key]
	if !ok {
		state = &probeState{}
		e.probes[key] = state
	}
	return state
}

func (e *Engine) resolve(ctx context.Context, script string) (*reflectSnapshot, []string, error) {
	mode := render.Getenv(ctx, "CCX_EXEC_MCP")
	if mode == "off" {
		return nil, nil, nil
	}
	refresh := mode == "refresh"
	entered := e.now()
	inv, probedAt, cached := e.inventories.Load(ctx)

	if script != "" && cached && !refresh && !referencesMCP(script, inv.Servers) {
		return nil, nil, nil
	}

	var notes []string
	if fresh := cached && e.now().Sub(probedAt) < inventoryTTL && !refresh; !fresh {
		probed, probeNotes, degraded, err := e.probe(ctx, inv, probedAt, entered, cached)
		if err != nil {
			return nil, nil, err
		}
		if degraded {
			return nil, probeNotes, nil
		}
		inv, notes = probed, probeNotes
		if script != "" && !referencesMCP(script, inv.Servers) {
			return nil, nil, nil
		}
	}

	notes = append(notes, inv.Notes...)
	if len(inv.Servers) == 0 {
		return nil, notes, nil
	}
	cat, err := resolveCatalog(ctx, e.store, inv, e.connect)
	if err != nil {
		return nil, notes, err
	}
	for _, sc := range cat.Servers {
		if sc.Note != "" {
			notes = append(notes, sc.Note)
		}
	}
	snap, err := e.reflector.snapshot(ctx, cat)
	if err != nil {
		notes = append(notes, fmt.Sprintf("closing dropped servers: %v", err))
	}
	return snap, notes, nil
}

func (e *Engine) probe(ctx context.Context, cachedInv Inventory, probedAt, entered time.Time, cached bool) (Inventory, []string, bool, error) {
	state := e.probeStateFor(inventoryKey(ctx))
	state.mu.Lock()
	defer state.mu.Unlock()

	if latest, latestAt, ok := e.inventories.Load(ctx); ok && latestAt.After(probedAt) {
		return latest, nil, false, nil
	}
	if !state.failedAt.IsZero() && state.failedAt.After(entered) {
		return e.probeFailure(cachedInv, probedAt, cached, state.failErr)
	}

	inv, err := e.discover(ctx)
	if err != nil && errors.Is(err, errBadTimeout) {
		return Inventory{}, nil, false, err
	}
	if err == nil {
		if serr := e.inventories.Save(ctx, inv, e.now()); serr != nil {
			return Inventory{}, nil, false, fmt.Errorf("save inventory: %w", serr)
		}
		return inv, nil, false, nil
	}
	state.failedAt, state.failErr = e.now(), err
	return e.probeFailure(cachedInv, probedAt, cached, err)
}

func (e *Engine) probeFailure(cachedInv Inventory, probedAt time.Time, cached bool, err error) (Inventory, []string, bool, error) {
	if cached {
		age := e.now().Sub(probedAt).Truncate(time.Second)
		return cachedInv, []string{fmt.Sprintf("%v; using mcp inventory cached %s ago", err, age)}, false, nil
	}
	return Inventory{}, []string{fmt.Sprintf("mcp reflection unavailable: %v", err)}, true, nil
}

func (e *Engine) builtins() map[string]HostFunc {
	funcs := Ops(e.caller)
	funcs["sh"] = Sh()
	return funcs
}

func merge(builtin, reflected map[string]HostFunc) (map[string]HostFunc, []string) {
	merged := make(map[string]HostFunc, len(builtin)+len(reflected))
	var notes []string
	for _, name := range slices.Sorted(maps.Keys(reflected)) {
		if _, ok := builtin[name]; ok {
			notes = append(notes, fmt.Sprintf("reflected tool %s is shadowed by the ccx builtin of the same name", name))
			continue
		}
		merged[name] = reflected[name]
	}
	maps.Copy(merged, builtin)
	return merged, notes
}
