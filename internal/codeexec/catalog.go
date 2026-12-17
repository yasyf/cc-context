package codeexec

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/errgroup"

	"github.com/yasyf/cc-context/internal/cache"
)

// ToolInfo describes one reflected MCP tool as a sandbox host function.
type ToolInfo struct {
	Server      string
	Tool        string
	FuncName    string
	Params      []string
	Summary     string
	ReadOnly    bool
	Destructive *bool
}

// ServerCatalog is one server's reflected tools and any warning or failure note.
type ServerCatalog struct {
	Spec  ServerSpec
	Tools []ToolInfo
	Note  string
}

// Catalog is the reflected tool surface built for one inventory hash.
type Catalog struct {
	Hash    string
	Built   time.Time
	Servers []ServerCatalog
}

// CatalogStore caches catalogs across engine instances.
type CatalogStore interface {
	Load() (*Catalog, bool)
	Save(*Catalog) error
	WithLock(ctx context.Context, fn func() error) error
}

type scopedCatalogStore interface {
	loadScoped(scopeKey, hash string) (*Catalog, bool)
	saveScoped(scopeKey string, cat *Catalog) error
}

const maxMemoryCatalogs = 64

type memoryStore struct {
	buildMu sync.Mutex
	mu      sync.Mutex
	cat     *Catalog
	scoped  map[string]*Catalog
}

// NewMemoryStore returns a process-local CatalogStore for tests and callers
// that must not touch the disk cache.
func NewMemoryStore() CatalogStore {
	return &memoryStore{scoped: map[string]*Catalog{}}
}

func (s *memoryStore) Load() (*Catalog, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cat, s.cat != nil
}

func (s *memoryStore) Save(cat *Catalog) error {
	return s.saveScoped("", cat)
}

func (s *memoryStore) loadScoped(scopeKey, hash string) (*Catalog, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cat, ok := s.scoped[scopeKey+"\x00"+hash]; ok {
		return cat, true
	}
	if scopeKey == "" && s.cat != nil && s.cat.Hash == hash {
		return s.cat, true
	}
	return nil, false
}

func (s *memoryStore) saveScoped(scopeKey string, cat *Catalog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cat = cat
	if cat == nil {
		return nil
	}
	key := scopeKey + "\x00" + cat.Hash
	if len(s.scoped) >= maxMemoryCatalogs {
		if _, exists := s.scoped[key]; !exists {
			var oldestKey string
			var oldestBuilt time.Time
			for k, existing := range s.scoped {
				if oldestKey == "" || existing.Built.Before(oldestBuilt) {
					oldestKey = k
					oldestBuilt = existing.Built
				}
			}
			delete(s.scoped, oldestKey)
		}
	}
	s.scoped[key] = cat
	return nil
}

func (s *memoryStore) WithLock(_ context.Context, fn func() error) error {
	s.buildMu.Lock()
	defer s.buildMu.Unlock()
	return fn()
}

type diskStore struct {
	dir string
}

// NewDiskStore returns the shared on-disk CatalogStore under the ccx cache dir.
func NewDiskStore(ctx context.Context) (CatalogStore, error) {
	dir, err := cache.Dir(ctx, "exec")
	if err != nil {
		return nil, fmt.Errorf("resolve exec cache dir: %w", err)
	}
	return &diskStore{dir: dir}, nil
}

func (s *diskStore) path() string { return filepath.Join(s.dir, "catalog.json") }

func (s *diskStore) Load() (*Catalog, bool) {
	data, err := os.ReadFile(s.path())
	if err != nil {
		return nil, false
	}
	var cat Catalog
	if err := json.Unmarshal(data, &cat); err != nil {
		return nil, false
	}
	return &cat, true
}

func (s *diskStore) Save(cat *Catalog) error {
	data, err := json.Marshal(cat)
	if err != nil {
		return fmt.Errorf("encode catalog: %w", err)
	}
	if err := cache.Store(s.path(), data, 0o600); err != nil {
		return fmt.Errorf("store catalog: %w", err)
	}
	return nil
}

func (s *diskStore) WithLock(ctx context.Context, fn func() error) error {
	return cache.WithLock(ctx, s.dir, "catalog", fn)
}

const (
	serverTimeout    = 15 * time.Second
	buildConcurrency = 4
)

func resolveCatalog(ctx context.Context, store CatalogStore, inv Inventory, connect connectFunc) (*Catalog, error) {
	scopeKey := connectionScope(ctx)
	load := func() (*Catalog, bool) {
		if scoped, ok := store.(scopedCatalogStore); ok {
			return scoped.loadScoped(scopeKey, inv.Hash)
		}
		cat, ok := store.Load()
		return cat, ok && cat.Hash == inv.Hash
	}
	save := func(cat *Catalog) error {
		if scoped, ok := store.(scopedCatalogStore); ok {
			return scoped.saveScoped(scopeKey, cat)
		}
		return store.Save(cat)
	}

	if cat, ok := load(); ok {
		return cat, nil
	}
	var cat *Catalog
	err := store.WithLock(ctx, func() error {
		if loaded, ok := load(); ok {
			cat = loaded
			return nil
		}
		cat = buildCatalog(ctx, inv, connect, serverTimeout)
		return save(cat)
	})
	if err != nil {
		return nil, fmt.Errorf("resolve catalog: %w", err)
	}
	return cat, nil
}

func buildCatalog(ctx context.Context, inv Inventory, connect connectFunc, timeout time.Duration) *Catalog {
	cat := &Catalog{Hash: inv.Hash, Built: time.Now(), Servers: make([]ServerCatalog, len(inv.Servers))}
	var g errgroup.Group
	g.SetLimit(buildConcurrency)
	for i, spec := range inv.Servers {
		g.Go(func() error {
			cat.Servers[i] = probeServer(ctx, spec, connect, timeout)
			return nil
		})
	}
	_ = g.Wait()
	return cat
}

func probeServer(ctx context.Context, spec ServerSpec, connect connectFunc, timeout time.Duration) ServerCatalog {
	sc := ServerCatalog{Spec: spec}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	session, err := connect(ctx, spec)
	if err != nil {
		sc.Note = fmt.Sprintf("not reflected: connect %s: %v", spec.Name, err)
		return sc
	}
	defer func() { _ = session.Close() }()
	var raw []*mcp.Tool
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			sc.Note = fmt.Sprintf("not reflected: list tools on %s: %v", spec.Name, err)
			return sc
		}
		raw = append(raw, tool)
	}
	sc.Tools = make([]ToolInfo, len(raw))
	for i, tool := range raw {
		sc.Tools[i] = toolInfo(spec, tool)
	}
	sc.Note = classify(spec, raw)
	return sc
}

func classify(spec ServerSpec, tools []*mcp.Tool) string {
	if spec.URL != "" || len(tools) == 0 {
		return ""
	}
	readOnly, openWorld := 0, 0
	for _, t := range tools {
		if t.Annotations == nil {
			continue
		}
		if t.Annotations.ReadOnlyHint {
			readOnly++
		}
		if t.Annotations.OpenWorldHint != nil && *t.Annotations.OpenWorldHint {
			openWorld++
		}
	}
	if readOnly == len(tools) || openWorld*2 > len(tools) {
		return ""
	}
	return fmt.Sprintf("reflected %s as a fresh instance — if it needs live session state, set CCX_EXEC_MCP_DENY=%s", spec.Name, spec.Name)
}

func toolInfo(spec ServerSpec, tool *mcp.Tool) ToolInfo {
	info := ToolInfo{
		Server:   spec.Name,
		Tool:     tool.Name,
		FuncName: spec.Prefix + "_" + sanitizeIdent(tool.Name),
		Params:   schemaParams(tool.InputSchema),
		Summary:  firstSentence(tool.Description),
	}
	if tool.Annotations != nil {
		info.ReadOnly = tool.Annotations.ReadOnlyHint
		info.Destructive = tool.Annotations.DestructiveHint
	}
	return info
}

func schemaParams(schema any) []string {
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil
	}
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil
	}
	required := make(map[string]bool, len(s.Required))
	var params []string
	for _, name := range slices.Sorted(slices.Values(s.Required)) {
		if _, ok := s.Properties[name]; ok {
			required[name] = true
			params = append(params, name)
		}
	}
	var optional []string
	for name := range s.Properties {
		if !required[name] {
			optional = append(optional, name)
		}
	}
	return append(params, slices.Sorted(slices.Values(optional))...)
}

const summaryMax = 120

func firstSentence(desc string) string {
	desc = strings.TrimSpace(desc)
	if i := strings.Index(desc, "\n"); i >= 0 {
		desc = strings.TrimSpace(desc[:i])
	}
	if i := strings.Index(desc, ". "); i >= 0 {
		desc = desc[:i+1]
	}
	if r := []rune(desc); len(r) > summaryMax {
		desc = strings.TrimSpace(string(r[:summaryMax-1])) + "…"
	}
	return desc
}
