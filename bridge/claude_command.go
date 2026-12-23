package bridge

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// claudeNativeWorkTools: Claude's own read / write / search / shell tools, switched off when the gateway agent hands
// that work to Vantaloom's sandboxed tools (on Windows the shell tool is PowerShell, elsewhere Bash).
var claudeNativeWorkTools = []string{"Read", "Write", "Edit", "MultiEdit", "NotebookEdit", "Bash", "PowerShell", "Glob", "Grep"}

// vantaloomToolsClaudeHasNatively: Vantaloom MCP tools that duplicate a Claude tool (Read/Write/Edit, Glob/Grep,
// Bash/PowerShell with its background tasks). With native tools kept they are not offered, so the toolset has one
// tool per job (E5-tool-audit-should.md S1). The plan checklist is not on the mount (Vantaloom's update_plan is the
// Vantaloom agent's own session tool), so TodoWrite has no twin.
var vantaloomToolsClaudeHasNatively = []string{
	"mcp__vantaloom__vantaloom_read_file",
	"mcp__vantaloom__vantaloom_write_file",
	"mcp__vantaloom__vantaloom_edit_file",
	"mcp__vantaloom__vantaloom_glob",
	"mcp__vantaloom__vantaloom_grep",
	"mcp__vantaloom__vantaloom_exec",
	"mcp__vantaloom__vantaloom_process_input",
	"mcp__vantaloom__vantaloom_process_output",
	"mcp__vantaloom__vantaloom_process_kill",
}

// keepsSessionFile: all tracks (including Official Subscription) now keep Claude's native session file so
// native `--resume <sid> --resume-session-at <uuid>` rollback works cleanly without手工改写 JSONL.
// Danger reflection remains strictly gated on `!b.opts.OfficialTrack`.
func (b *Bridge) keepsSessionFile() bool {
	return true
}

func (b *Bridge) supportsDangerReflection() bool {
	return !b.opts.OfficialTrack
}

// claudeCommand is how this session's CLI is started: executable, arguments (alias prefix first), working folder and
// environment — everything but the session flags, so a reflection fork runs the very same CLI setup.
type claudeCmd struct {
	bin  string
	args []string
	dir  string
	env  []string
}

func (b *Bridge) claudeCommand(s *claudeSession) (claudeCmd, error) {
	s.mu.Lock()
	modelID := s.modelID
	modeID := s.modeID
	effort := s.effort
	cwd := s.cwd
	addDirs := append([]string(nil), s.addDirs...)
	sysAppend := s.sysAppend
	mcpCfg := s.mcpCfgPath
	s.mu.Unlock()

	cliArgs := []string{
		"-p",
		"--verbose",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--include-partial-messages",
	}
	if b.opts.DirectTrack {
		if idx := strings.Index(modelID, "::"); idx >= 0 && idx+2 < len(modelID) {
			modelID = modelID[idx+2:]
		}
	}
	if modelID != "" && modelID != "default" {
		cliArgs = append(cliArgs, "--model", modelID)
	}
	if effort != "" {
		cliArgs = append(cliArgs, "--effort", effort)
	}
	mappedMode := mapVantaloomModeToClaude(modeID, b.opts.OfficialTrack)
	cliArgs = append(cliArgs, "--allow-dangerously-skip-permissions", "--permission-prompt-tool", "stdio")
	if mappedMode != "" && mappedMode != "default" {
		cliArgs = append(cliArgs, "--permission-mode", mappedMode)
	}
	for _, d := range addDirs {
		if strings.TrimSpace(d) != "" {
			cliArgs = append(cliArgs, "--add-dir", strings.TrimSpace(d))
		}
	}
	if mcpCfg != "" {
		cliArgs = append(cliArgs, "--mcp-config", mcpCfg)
		if b.opts.StrictMCPConfig && !hasClaudeManagedMcpConfig() {
			cliArgs = append(cliArgs, "--strict-mcp-config")
		}
	}
	if settingsFile := strings.TrimSpace(b.opts.SettingsFilePath); settingsFile != "" {
		cliArgs = append(cliArgs, "--settings", settingsFile)
	}
	if dir := strings.TrimSpace(b.opts.PluginDir); dir != "" {
		cliArgs = append(cliArgs, "--plugin-dir", dir)
	}

	env := stripAmbientClaudeHostEnv(os.Environ())
	// What a sub-agent says while its caller waits for it is part of the flow too; the CLI leaves it out by default.
	env = append(env, "CLAUDE_CODE_FORWARD_SUBAGENT_TEXT=1")
	if b.opts.DirectTrack {
		if b.opts.NativeSearchOff {
			cliArgs = append(cliArgs, "--disallowedTools", "WebSearch")
		}
		relayURL, rErr := b.ensureDirectRelay()
		if rErr != nil {
			return claudeCmd{}, fmt.Errorf("start claude direct relay: %w", rErr)
		}
		env = append(env,
			"ANTHROPIC_BASE_URL="+relayURL,
			"ANTHROPIC_AUTH_TOKEN=vantaloom-direct-local",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		)
		if modelID != "" && modelID != "default" {
			env = append(env,
				"ANTHROPIC_MODEL="+modelID,
				"ANTHROPIC_SMALL_FAST_MODEL="+modelID,
				"ANTHROPIC_DEFAULT_HAIKU_MODEL="+modelID,
				"ANTHROPIC_DEFAULT_SONNET_MODEL="+modelID,
				"ANTHROPIC_DEFAULT_OPUS_MODEL="+modelID,
			)
		}
		if mcpCfg != "" {
			cliArgs = append(cliArgs, "--allowedTools", "mcp__vantaloom")
		}
	} else if !b.opts.OfficialTrack {
		b.mu.RLock()
		gw := b.gwURL
		b.mu.RUnlock()
		if gw != "" {
			env = append(env,
				"ANTHROPIC_BASE_URL="+strings.TrimRight(gw, "/"),
				"ANTHROPIC_AUTH_TOKEN=vantaloom-local",
				"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
			)
		}
		if modelID != "" && modelID != "default" {
			env = append(env,
				"ANTHROPIC_MODEL="+modelID,
				"ANTHROPIC_SMALL_FAST_MODEL="+modelID,
				"ANTHROPIC_DEFAULT_HAIKU_MODEL="+modelID,
				"ANTHROPIC_DEFAULT_SONNET_MODEL="+modelID,
				"ANTHROPIC_DEFAULT_OPUS_MODEL="+modelID,
			)
		}
		env = append(env, b.modelWindowEnv(modelID)...)
		if raw := strings.TrimSpace(b.opts.SubagentEnvJSON); raw != "" {
			var subEnv []string
			if err := json.Unmarshal([]byte(raw), &subEnv); err != nil {
				return claudeCmd{}, fmt.Errorf("sub-agent model environment: %w", err)
			}
			env = append(env, subEnv...)
		}
		if mcpCfg != "" {
			cliArgs = append(cliArgs, "--allowedTools", "mcp__vantaloom")
		}
		if b.opts.StripNativeTools {
			cliArgs = append(cliArgs, "--disallowedTools", strings.Join(claudeNativeWorkTools, ","))
		} else if mcpCfg != "" {
			cliArgs = append(cliArgs, "--disallowedTools", strings.Join(vantaloomToolsClaudeHasNatively, ","))
		}
		if sysAppend != "" {
			cliArgs = append(cliArgs, "--append-system-prompt", sysAppend)
		}
	}

	var prefixArgs []string
	if rawPfx := strings.TrimSpace(os.Getenv("VTL_CLAUDE_PREFIX_ARGS")); rawPfx != "" {
		_ = json.Unmarshal([]byte(rawPfx), &prefixArgs)
	}
	return claudeCmd{
		bin:  b.opts.ClaudeExecutablePath,
		args: append(append([]string(nil), prefixArgs...), cliArgs...),
		dir:  cwd,
		env:  env,
	}, nil
}

// IsNativeClaudeOrAliasCLI reports whether `resolvedPath` is the native `claude` CLI or a user-configured
// launch alias (as opposed to an external `*-acp` wrapper binary).
func IsNativeClaudeOrAliasCLI(resolvedPath string) bool {
	base := strings.ToLower(filepath.Base(resolvedPath))
	return !strings.Contains(base, "-acp") && !strings.Contains(base, "_acp")
}

var ambientClaudeHostEnvVars = map[string]struct{}{
	"CLAUDECODE":                   {},
	"CLAUDE_CODE_SESSION_ID":       {},
	"CLAUDE_CODE_HOST_SESSION_ID":  {},
	"CLAUDE_CODE_CHILD_SESSION":    {},
	"CLAUDE_CODE_SESSION_ATTENDED": {},
	"CLAUDE_CODE_MESSAGING_SOCKET": {},
	"CLAUDE_CODE_MESSAGING_TOKEN":  {},
	"CLAUDE_CODE_EXECPATH":         {},
	"ELECTRON_RUN_AS_NODE":         {},
}

func stripAmbientClaudeHostEnv(in []string) []string {
	out := make([]string, 0, len(in))
	for _, kv := range in {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, drop := ambientClaudeHostEnvVars[strings.ToUpper(strings.TrimSpace(k))]; drop {
				continue
			}
		}
		out = append(out, kv)
	}
	return out
}

// hasClaudeManagedMcpConfig mirrors t3code ClaudeHome.ts: Claude Code forbids --strict-mcp-config when an enterprise
// managed-mcp.json is installed on the machine.
func hasClaudeManagedMcpConfig() bool {
	return hasClaudeManagedMcpConfigFor(runtime.GOOS, os.Getenv("ProgramFiles"), func(p string) bool {
		st, err := os.Stat(p)
		return err == nil && !st.IsDir()
	})
}

func hasClaudeManagedMcpConfigFor(goos, programFiles string, fileExists func(string) bool) bool {
	var p string
	switch goos {
	case "darwin":
		p = "/Library/Application Support/ClaudeCode/managed-mcp.json"
	case "windows":
		pf := strings.TrimSpace(programFiles)
		if pf == "" {
			pf = `C:\Program Files`
		}
		p = filepath.Join(pf, "ClaudeCode", "managed-mcp.json")
	default:
		p = "/etc/claude-code/managed-mcp.json"
	}
	return fileExists != nil && fileExists(p)
}
