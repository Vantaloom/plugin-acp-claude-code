package bridge

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// claudeNativeDirsFor discovers the current Claude Code session's own native scratchpad and (on isolated
// non-official tracks) per-conversation plan folder on disk.
//
// Why `filepath.Glob(filepath.Join(tempBase, "*", cliSessionID, "scratchpad"))`:
//   - Claude Code 2.1.337 derives `<projectKey>` via `sanitizePath(cwd)` (`D--Projects-Vantaloom-ui`), whereas
//     2.1.350+ uses a 16-hex-char hash (`2745c2f1e02949ce`), while `<cliSessionID>` is a 128-bit session UUID.
//   - Matching `*` under `claudeTempDir()` works identically across every CLI version and platform (Windows
//     `%TEMP%\claude`, macOS `/private/tmp/claude-<uid>`, Linux `$TMPDIR/claude-<uid>`).
func claudeNativeDirsFor(tempBase, cliSessionID, isolatedConfigDir string, officialTrack bool) []acp.NativeDirReport {
	var out []acp.NativeDirReport
	sid := strings.TrimSpace(cliSessionID)
	if sid != "" && sid != "." && sid != ".." && !strings.ContainsAny(sid, `/\*?[]`) && strings.TrimSpace(tempBase) != "" {
		pattern := filepath.Join(tempBase, "*", sid, "scratchpad")
		matches, err := filepath.Glob(pattern)
		if err == nil {
			slices.Sort(matches)
			for _, m := range matches {
				if st, sErr := os.Stat(m); sErr == nil && st.IsDir() {
					out = append(out, acp.NativeDirReport{
						Path:     filepath.Clean(m),
						Label:    "Claude Code · scratchpad",
						ReadOnly: true,
					})
					break
				}
			}
		}
	}
	// Official-track `~/.claude/plans` is shared across all user sessions and excluded ("只列本会话的那一份");
	// isolated non-official `CLAUDE_CONFIG_DIR` belongs strictly to this conversation.
	if !officialTrack {
		if cfg := strings.TrimSpace(isolatedConfigDir); cfg != "" {
			plansDir := filepath.Join(cfg, "plans")
			if st, sErr := os.Stat(plansDir); sErr == nil && st.IsDir() {
				out = append(out, acp.NativeDirReport{
					Path:     filepath.Clean(plansDir),
					Label:    "Claude Code · plans",
					ReadOnly: true,
				})
			}
		}
	}
	return out
}

func (b *Bridge) noteClaudeSessionID(s *claudeSession, rawSessionID string) {
	sid := strings.TrimSpace(rawSessionID)
	if sid == "" || sid == "default" {
		return
	}
	s.mu.Lock()
	if s.cliSessionID == "" {
		s.cliSessionID = sid
	}
	s.mu.Unlock()
	b.syncNativeDirs(s)
}

func (b *Bridge) syncNativeDirs(s *claudeSession) {
	if s == nil {
		return
	}
	s.mu.Lock()
	sid := s.cliSessionID
	prev := slices.Clone(s.reportedNativeDirs)
	s.mu.Unlock()

	dirs := claudeNativeDirsFor(claudeTempDir(), sid, os.Getenv("CLAUDE_CONFIG_DIR"), b.opts.OfficialTrack)
	if len(dirs) == 0 || slices.Equal(prev, dirs) {
		return
	}
	s.mu.Lock()
	if slices.Equal(s.reportedNativeDirs, dirs) {
		s.mu.Unlock()
		return
	}
	s.reportedNativeDirs = slices.Clone(dirs)
	s.mu.Unlock()

	b.emitUpdate(s.id, acp.NativeDirsUpdate(dirs))
}
