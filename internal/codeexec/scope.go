package codeexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"

	"github.com/yasyf/cc-context/internal/harness"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/workspace"
)

func effectiveContextEnv(ctx context.Context) map[string]string {
	raw := render.EnvFrom(ctx)
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for _, kv := range raw {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "CCX_EXEC_MCP" || k == "CCX_EXEC_MCP_TIMEOUT" {
			continue
		}
		out[k] = v
	}
	return out
}

func hasContextEnv(ctx context.Context, key string) bool {
	for _, kv := range render.EnvFrom(ctx) {
		if k, _, ok := strings.Cut(kv, "="); ok && k == key {
			return true
		}
	}
	return false
}

func connectionScope(ctx context.Context) string {
	root := workspace.DeclaredFrom(ctx)
	env := effectiveContextEnv(ctx)
	if root == "" && len(env) == 0 {
		return ""
	}
	h := sha256.New()
	_, _ = h.Write([]byte("root=" + root + "\x00"))
	writeSortedEnv(h, env)
	return hex.EncodeToString(h.Sum(nil))
}

func inventoryScope(ctx context.Context) string {
	allow, deny := mcpFilterEnv(ctx)
	h := sha256.New()
	_, _ = h.Write([]byte("harness=" + string(harness.Detect(ctx)) + "\x00"))
	_, _ = h.Write([]byte("allow=" + allow + "\x00"))
	_, _ = h.Write([]byte("deny=" + deny + "\x00"))
	writeSortedEnv(h, effectiveContextEnv(ctx))
	return hex.EncodeToString(h.Sum(nil))
}

func inventoryKey(ctx context.Context) string {
	root, _ := workspace.RootFrom(ctx)
	return root + "\x00" + inventoryScope(ctx)
}

func writeSortedEnv(h interface{ Write([]byte) (int, error) }, env map[string]string) {
	if len(env) == 0 {
		return
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, _ = h.Write([]byte(k + "=" + env[k] + "\x00"))
	}
}
