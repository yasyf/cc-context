package codeexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/yasyf/cc-context/internal/cache"
	"github.com/yasyf/cc-context/internal/harness"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/workspace"
)

const (
	inventoryTTL         = 15 * time.Minute
	maxMemoryInventories = 64
)

// InventoryStore caches one discovery probe across Engine instances, keyed by
// the project root and caller context it probed. A corrupt or missing record
// reads as a miss.
type InventoryStore interface {
	Load(context.Context) (Inventory, time.Time, bool)
	Save(context.Context, Inventory, time.Time) error
}

type inventoryEnvelope struct {
	Probed    time.Time    `json:"probed"`
	Harness   harness.Kind `json:"harness,omitempty"`
	Allow     string       `json:"allow"`
	Deny      string       `json:"deny"`
	Inventory Inventory    `json:"inventory"`
}

func mcpFilterEnv(ctx context.Context) (allow, deny string) {
	return render.Getenv(ctx, "CCX_EXEC_MCP_ALLOW"), render.Getenv(ctx, "CCX_EXEC_MCP_DENY")
}

func (env *inventoryEnvelope) valid(ctx context.Context) bool {
	if env.Probed.IsZero() {
		return false
	}
	allow, deny := mcpFilterEnv(ctx)
	return env.Harness == harness.Detect(ctx) && env.Allow == allow && env.Deny == deny
}

type memoryInventoryStore struct {
	mu   sync.Mutex
	envs map[string]*inventoryEnvelope
}

// NewMemoryInventoryStore returns a process-local InventoryStore for tests and
// the resident facade, which caches within one process lifetime.
func NewMemoryInventoryStore() InventoryStore {
	return &memoryInventoryStore{envs: map[string]*inventoryEnvelope{}}
}

func (s *memoryInventoryStore) Load(ctx context.Context) (Inventory, time.Time, bool) {
	key := inventoryKey(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	env := s.envs[key]
	if env == nil || !env.valid(ctx) {
		return Inventory{}, time.Time{}, false
	}
	return env.Inventory, env.Probed, true
}

func (s *memoryInventoryStore) Save(ctx context.Context, inv Inventory, probed time.Time) error {
	key := inventoryKey(ctx)
	allow, deny := mcpFilterEnv(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.envs) >= maxMemoryInventories {
		if _, exists := s.envs[key]; !exists {
			var oldestKey string
			var oldestTime time.Time
			for k, existing := range s.envs {
				if oldestKey == "" || existing.Probed.Before(oldestTime) {
					oldestKey = k
					oldestTime = existing.Probed
				}
			}
			delete(s.envs, oldestKey)
		}
	}
	s.envs[key] = &inventoryEnvelope{Probed: probed, Harness: harness.Detect(ctx), Allow: allow, Deny: deny, Inventory: inv}
	return nil
}

type diskInventoryStore struct {
	dir       string
	pinnedDir bool
	root      func(context.Context) (string, error)
}

// NewDiskInventoryStore returns the on-disk InventoryStore under the shared
// exec cache dir, keyed per call by project root and caller context.
func NewDiskInventoryStore(ctx context.Context) (InventoryStore, error) {
	dir, err := cache.Dir(ctx, "exec")
	if err != nil {
		return nil, fmt.Errorf("resolve exec cache dir: %w", err)
	}
	return &diskInventoryStore{dir: dir, root: workspace.RootFrom}, nil
}

func newDiskInventoryStore(dir, root string) *diskInventoryStore {
	return &diskInventoryStore{dir: dir, pinnedDir: true, root: func(context.Context) (string, error) { return root, nil }}
}

func (s *diskInventoryStore) path(ctx context.Context) (string, error) {
	root, err := s.root(ctx)
	if err != nil {
		return "", fmt.Errorf("resolve project root: %w", err)
	}
	dir := s.dir
	if !s.pinnedDir && hasContextEnv(ctx, "CLAUDE_PLUGIN_DATA") {
		resolved, err := cache.Dir(ctx, "exec")
		if err != nil {
			return "", fmt.Errorf("resolve exec cache dir: %w", err)
		}
		dir = resolved
	}
	sum := sha256.Sum256([]byte(root + "\x00" + inventoryScope(ctx)))
	return filepath.Join(dir, "inventory-"+hex.EncodeToString(sum[:])[:16]+".json"), nil
}

func (s *diskInventoryStore) Load(ctx context.Context) (Inventory, time.Time, bool) {
	path, err := s.path(ctx)
	if err != nil {
		return Inventory{}, time.Time{}, false
	}
	data, err := os.ReadFile(path) //nolint:gosec
	if err != nil {
		return Inventory{}, time.Time{}, false
	}
	var env inventoryEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return Inventory{}, time.Time{}, false
	}
	if !env.valid(ctx) {
		return Inventory{}, time.Time{}, false
	}
	return env.Inventory, env.Probed, true
}

func (s *diskInventoryStore) Save(ctx context.Context, inv Inventory, probed time.Time) error {
	path, err := s.path(ctx)
	if err != nil {
		return err
	}
	allow, deny := mcpFilterEnv(ctx)
	data, err := json.Marshal(inventoryEnvelope{Probed: probed, Harness: harness.Detect(ctx), Allow: allow, Deny: deny, Inventory: inv})
	if err != nil {
		return fmt.Errorf("encode inventory: %w", err)
	}
	if err := cache.Store(path, data, 0o600); err != nil {
		return fmt.Errorf("store inventory: %w", err)
	}
	return nil
}
