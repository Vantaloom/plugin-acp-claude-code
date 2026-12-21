package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// isolatedClaudeConfigDir is the CLAUDE_CONFIG_DIR of a gateway / direct-endpoint launch: inside the conversation's
// runtime directory, created private. The user's own ~/.claude is never handed to these modes (the CLI would write
// plan files, todos and state there); only the user's instruction files (CLAUDE.md, rules/*.md) are copied in
// read-only so user-level rules work natively across every track (H12). When context sync is switched off for Claude
// Code, ~/.claude/skills is also copied in so Claude keeps its own user skills.
func isolatedClaudeConfigDir(req *acphostv1.PrepareLaunchRequest) (string, error) {
	rtDir := strings.TrimSpace(req.GetRuntimeDataDir())
	if rtDir == "" {
		return "", connect.NewError(connect.CodeInvalidArgument, errors.New("runtime_data_dir is required to isolate the claude config directory"))
	}
	dir := filepath.Join(rtDir, "claude-config")
	if err := os.RemoveAll(dir); err != nil {
		return "", fmt.Errorf("reset isolated claude config dir %q: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create isolated claude config dir %q: %w", dir, err)
	}
	realCfg, err := claudeConfigDir()
	if err != nil {
		return "", err
	}
	if filepath.Clean(realCfg) != filepath.Clean(dir) {
		if err := adapterkit.CopyUserFileIfPresent(filepath.Join(realCfg, "CLAUDE.md"), filepath.Join(dir, "CLAUDE.md")); err != nil {
			return "", fmt.Errorf("bring the user's CLAUDE.md into the isolated config dir: %w", err)
		}
		if err := adapterkit.CopyUserTreeIfPresent(filepath.Join(realCfg, "rules"), filepath.Join(dir, "rules")); err != nil {
			return "", fmt.Errorf("bring the user's rules into the isolated config dir: %w", err)
		}
		if req.GetContextSyncDisabled() {
			if err := adapterkit.CopyUserTreeIfPresent(filepath.Join(realCfg, "skills"), filepath.Join(dir, "skills")); err != nil {
				return "", fmt.Errorf("bring the user's skills into the isolated config dir: %w", err)
			}
		}
	}
	return dir, nil
}
