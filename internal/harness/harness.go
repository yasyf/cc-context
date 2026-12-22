// Package harness detects the host coding-agent harness (Claude Code, Codex,
// pi, Cursor IDE/CLI, Cursor Cloud Agents, or Grok) and adapts MCP discovery,
// commit trailers, CI watching, and pull-request policy accordingly.
package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/yasyf/cc-context/internal/render"
)

// Kind identifies the host harness driving ccx.
type Kind string

const (
	// KindUnknown means ccx was invoked from an ordinary interactive shell
	// rather than a recognized coding-agent harness.
	KindUnknown Kind = ""
	// KindClaudeCode is Anthropic's Claude Code CLI/IDE harness.
	KindClaudeCode Kind = "claude"
	// KindCodex is OpenAI's Codex CLI harness.
	KindCodex Kind = "codex"
	// KindCursorIDE is Cursor IDE or cursor-agent CLI.
	KindCursorIDE Kind = "cursor"
	// KindCursorCloud is a Cursor Cloud Agent VM.
	KindCursorCloud Kind = "cursor-cloud"
	// KindGrok is the Grok TUI harness.
	KindGrok Kind = "grok"
	// KindPi is the pi coding-agent harness.
	KindPi Kind = "pi"
)

// Environment variables inspected for harness detection and session trailers.
const (
	EnvOverride             = "CCX_HARNESS"
	EnvClaudeSessionID      = "CLAUDE_CODE_SESSION_ID"
	EnvClaudeConfigDir      = "CLAUDE_CONFIG_DIR"
	EnvCodexThreadID        = "CODEX_THREAD_ID"
	EnvPiSessionID          = "PI_SESSION_ID"
	EnvPiSessionFile        = "PI_SESSION_FILE"
	EnvPiCodingAgent        = "PI_CODING_AGENT"
	EnvPiCodingAgentDir     = "PI_CODING_AGENT_DIR"
	EnvPiProjectDir         = "PI_PROJECT_DIR"
	EnvAIAgent              = "AI_AGENT"
	EnvCursorAgentSocket    = "CURSOR_AGENT_SOCKET"
	EnvCursorAgent          = "CURSOR_AGENT"
	EnvCursorVersion        = "CURSOR_VERSION"
	EnvCursorProjectDir     = "CURSOR_PROJECT_DIR"
	EnvCursorConversationID = "CURSOR_CONVERSATION_ID"
	EnvCursorPluginRoot     = "CURSOR_PLUGIN_ROOT"
	EnvGrokSessionID        = "GROK_SESSION_ID"

	envShipNoWatch = "CCX_SHIP_NO_WATCH"
)

// Detect returns the host harness observed in ctx's environment.
//
// CCX_HARNESS overrides auto-detection (use "none" to force KindUnknown).
// Claude Code, Codex, and pi session identifiers take precedence over ambient
// editor variables so launching them inside Cursor's terminal stays on their
// native lane.
func Detect(ctx context.Context) Kind {
	if override := strings.TrimSpace(render.Getenv(ctx, EnvOverride)); override != "" {
		switch strings.ToLower(override) {
		case "none", "unknown":
			return KindUnknown
		case string(KindClaudeCode):
			return KindClaudeCode
		case string(KindCodex):
			return KindCodex
		case string(KindPi):
			return KindPi
		case string(KindCursorIDE):
			return KindCursorIDE
		case string(KindCursorCloud):
			return KindCursorCloud
		case string(KindGrok):
			return KindGrok
		}
	}
	switch {
	case render.Getenv(ctx, EnvClaudeSessionID) != "":
		return KindClaudeCode
	case render.Getenv(ctx, EnvCodexThreadID) != "":
		return KindCodex
	case render.Getenv(ctx, EnvPiSessionID) != "",
		render.Getenv(ctx, EnvPiSessionFile) != "",
		render.Getenv(ctx, EnvPiCodingAgent) != "",
		strings.EqualFold(strings.TrimSpace(render.Getenv(ctx, EnvAIAgent)), "pi"):
		return KindPi
	case render.Getenv(ctx, EnvCursorAgentSocket) != "":
		return KindCursorCloud
	case render.Getenv(ctx, EnvCursorAgent) != "",
		render.Getenv(ctx, EnvCursorVersion) != "",
		render.Getenv(ctx, EnvCursorProjectDir) != "",
		render.Getenv(ctx, EnvCursorConversationID) != "",
		render.Getenv(ctx, EnvCursorPluginRoot) != "":
		return KindCursorIDE
	case render.Getenv(ctx, EnvGrokSessionID) != "":
		return KindGrok
	default:
		return KindUnknown
	}
}

// ClearEnv returns K= overrides that scrub every harness detection variable
// from a test context so ambient agent environments do not leak into tests.
func ClearEnv() []string {
	return []string{
		EnvOverride + "=",
		EnvClaudeSessionID + "=",
		EnvCodexThreadID + "=",
		EnvPiSessionID + "=",
		EnvPiSessionFile + "=",
		EnvPiCodingAgent + "=",
		EnvPiCodingAgentDir + "=",
		EnvPiProjectDir + "=",
		EnvAIAgent + "=",
		EnvCursorAgentSocket + "=",
		EnvCursorAgent + "=",
		EnvCursorVersion + "=",
		EnvCursorProjectDir + "=",
		EnvCursorConversationID + "=",
		EnvCursorPluginRoot + "=",
		EnvGrokSessionID + "=",
	}
}

// IsAgentSession reports whether k represents any managed coding-agent harness.
func (k Kind) IsAgentSession() bool {
	return k != KindUnknown
}

// IsCursor reports whether k is Cursor IDE, cursor-agent, or a Cursor Cloud Agent.
func (k Kind) IsCursor() bool {
	return k == KindCursorIDE || k == KindCursorCloud
}

// IsCloudAgent reports whether k is a Cursor Cloud Agent VM.
func (k Kind) IsCloudAgent() bool {
	return k == KindCursorCloud
}

// UsesCursorMCPConfig reports whether ccx exec should discover MCP servers
// directly from Cursor/Grok/pi config files instead of shelling out to claude.
func (k Kind) UsesCursorMCPConfig() bool {
	return k == KindCursorIDE || k == KindCursorCloud || k == KindGrok || k == KindPi
}

// ShouldWatchCI reports whether ccx vcs ship should block on a foreground CI
// watch when --no-watch was not explicitly passed.
func ShouldWatchCI(ctx context.Context) bool {
	if render.Getenv(ctx, envShipNoWatch) == "1" {
		return false
	}
	return !Detect(ctx).IsAgentSession()
}

// SkipPRCreation reports whether the host harness owns pull-request lifecycle
// through a dedicated tool rather than allowing gh pr mutations.
func SkipPRCreation(ctx context.Context) bool {
	return Detect(ctx).IsCloudAgent()
}

// CIWatchHint returns a short ship report segment naming the harness-native
// CI subscription mechanism when foreground watching is skipped, or "".
func CIWatchHint(ctx context.Context) string {
	if Detect(ctx).IsCloudAgent() {
		return "watch skipped (use cursor-subscriptions)"
	}
	return ""
}

// PRPolicyHint returns a short ship report segment explaining why PR mutation
// was skipped on a harness that manages pull requests natively, or "".
func PRPolicyHint(ctx context.Context) string {
	if Detect(ctx).IsCloudAgent() {
		return "PR skipped (use ManagePullRequest)"
	}
	return ""
}

// SessionTrailer returns the commit trailer line (without leading newlines)
// for the active harness, or "" when no trailer applies.
//
// Only Claude Code emits Claude-Session-Id, honoring attribution.commit in
// Claude's settings precedence. Cursor and other harnesses emit no trailer.
func SessionTrailer(ctx context.Context, root string) (string, error) {
	if Detect(ctx) != KindClaudeCode {
		return "", nil
	}
	id := render.Getenv(ctx, EnvClaudeSessionID)
	if id == "" {
		return "", nil
	}
	off, err := claudeCommitAttributionOff(ctx, root)
	if err != nil || off {
		return "", err
	}
	return "Claude-Session-Id: " + id, nil
}

func claudeCommitAttributionOff(ctx context.Context, root string) (bool, error) {
	userDir := render.Getenv(ctx, EnvClaudeConfigDir)
	if userDir == "" {
		home, err := render.Home(ctx)
		if err != nil {
			return false, fmt.Errorf("ship: resolve the Claude settings directory: %w", err)
		}
		userDir = filepath.Join(home, ".claude")
	}
	settingsByPrecedence := []string{
		filepath.Join(root, ".claude", "settings.local.json"),
		filepath.Join(root, ".claude", "settings.json"),
		filepath.Join(userDir, "settings.json"),
	}
	for _, path := range settingsByPrecedence {
		data, err := os.ReadFile(path) //nolint:gosec // Claude Code's own settings paths under repo root or config dir
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("ship: read %s: %w", path, err)
		}
		var settings struct {
			Attribution *struct {
				Commit *string `json:"commit"`
			} `json:"attribution"`
		}
		if err := json.Unmarshal(data, &settings); err != nil {
			return false, fmt.Errorf("ship: parse %s: %w", path, err)
		}
		if settings.Attribution != nil && settings.Attribution.Commit != nil {
			return *settings.Attribution.Commit == "", nil
		}
	}
	return false, nil
}
