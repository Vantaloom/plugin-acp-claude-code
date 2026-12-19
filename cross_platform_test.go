package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vantaloom.dev/plugins/acp-claude-code/transcript"
)

func TestClaudeCrossPlatformSearchDirsAndSubscriptionProbe(t *testing.T) {
	darwinDirs := claudeExtraSearchDirsFor("darwin", "/Users/alice", "", "")
	for _, want := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		if !slices.Contains(darwinDirs, want) {
			t.Fatalf("darwin ExtraSearchDirs missing %q: %v", want, darwinDirs)
		}
	}
	linuxDirs := claudeExtraSearchDirsFor("linux", "/home/alice", "", "")
	for _, want := range []string{"/usr/local/bin", "/snap/bin"} {
		if !slices.Contains(linuxDirs, want) {
			t.Fatalf("linux ExtraSearchDirs missing %q: %v", want, linuxDirs)
		}
	}

	// Custom CLAUDE_CONFIG_DIR subscription probe (including macOS Keychain login state recorded in .claude.json)
	customCfg := filepath.Join(t.TempDir(), "claude-custom")
	if err := os.MkdirAll(customCfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customCfg, ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"u1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ok, hint := detectClaudeOfficialSubscriptionFor(customCfg, filepath.Join(t.TempDir(), "empty-home"))
	if !ok || hint != "$CLAUDE_CONFIG_DIR/.claude.json" {
		t.Fatalf("expected custom CLAUDE_CONFIG_DIR subscription detection, got ok=%v hint=%q", ok, hint)
	}

	if !transcript.SameWorkspacePathForOS("windows", `C:\Projects\Demo`, `c:\projects\demo`) {
		t.Fatalf("expected case-insensitive Windows workspace match")
	}
	if transcript.SameWorkspacePathForOS("linux", "/home/alice/Repo", "/home/alice/repo") {
		t.Fatalf("expected case-sensitive Linux workspace match")
	}

	// P1-02: `/Users/alice/app` (< 200 chars) must NEVER prefix-match `-Users-alice-app-backend`!
	shortKey := claudeSanitizeProjectPath("/Users/alice/app")
	if claudeProjectDirMatchesKeyForOS("darwin", "-Users-alice-app-backend", shortKey) {
		t.Fatalf("CRITICAL P1-02 regression: short project key %q matched sibling -backend folder", shortKey)
	}
	if !claudeProjectDirMatchesKeyForOS("darwin", shortKey, shortKey) {
		t.Fatalf("expected exact project folder match for %q", shortKey)
	}
	longPath := "/Users/alice/" + strings.Repeat("deeply-nested-monorepo-segment/", 8)
	longKey := claudeSanitizeProjectPath(longPath)
	if len(longKey) != 200 || !claudeProjectDirMatchesKeyForOS("darwin", longKey+"-a1b2c3", longKey) {
		t.Fatalf("expected 200-char truncated project key to match hash suffix, len=%d", len(longKey))
	}
}
