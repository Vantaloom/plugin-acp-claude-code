package bridge

import (
	"slices"
	"strings"
	"testing"
)

func TestStripAmbientClaudeHostEnvAndManagedMcpPaths(t *testing.T) {
	rawEnv := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"HOME=/Users/alice",
		"CLAUDECODE=1",
		"CLAUDE_CODE_SESSION_ID=outer-sess",
		"CLAUDE_CODE_MESSAGING_SOCKET=/tmp/claude.sock",
		"CLAUDE_CODE_MESSAGING_TOKEN=secret",
		"ELECTRON_RUN_AS_NODE=1",
		"CLAUDE_CONFIG_DIR=/Users/alice/.claude-work",
	}
	cleaned := stripAmbientClaudeHostEnv(rawEnv)
	for _, kv := range cleaned {
		if strings.HasPrefix(kv, "CLAUDECODE=") ||
			strings.HasPrefix(kv, "CLAUDE_CODE_SESSION_ID=") ||
			strings.HasPrefix(kv, "CLAUDE_CODE_MESSAGING_SOCKET=") ||
			strings.HasPrefix(kv, "ELECTRON_RUN_AS_NODE=") {
			t.Fatalf("ambient host variable leaked into child env: %q", kv)
		}
	}
	if !slices.Contains(cleaned, "CLAUDE_CONFIG_DIR=/Users/alice/.claude-work") {
		t.Fatalf("expected CLAUDE_CONFIG_DIR preserved: %v", cleaned)
	}

	if !hasClaudeManagedMcpConfigFor("darwin", "", func(p string) bool {
		return p == "/Library/Application Support/ClaudeCode/managed-mcp.json"
	}) {
		t.Fatalf("expected darwin enterprise managed-mcp.json path")
	}
	if !hasClaudeManagedMcpConfigFor("linux", "", func(p string) bool {
		return p == "/etc/claude-code/managed-mcp.json"
	}) {
		t.Fatalf("expected linux enterprise managed-mcp.json path")
	}
}
