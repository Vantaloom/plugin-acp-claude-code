// Package bridge implements a pure-Go, zero-Node.js ACP v1 <-> `claude` (or user-configured launch alias)
// `--input-format stream-json --output-format stream-json` bridge:
//   - Zero scattered `.jsonl` files in `~/.claude/projects/`: the official subscription runs with
//     `--no-session-persistence`; the gateway / direct tracks keep the CLI's session file only inside the
//     conversation's own CLAUDE_CONFIG_DIR (reset at every launch), for danger-reflection forks (fork_reflection.go).
//   - 100% Official Subscription Safe in `OfficialTrack` mode: runs the genuine unmodified `claude`
//     (or user-configured launch alias) binary with its native toolset, native system prompt,
//     and ambient OAuth credentials untouched.
//   - Dynamically pulls available models directly from the running Claude CLI subprocess via
//     `control_request: { subtype: "initialize" }` (zero hardcoded model lists).
package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/proc"
)

// Options configures the pure-Go Claude Code stdio bridge.
type Options struct {
	ClaudeExecutablePath string
	OfficialTrack        bool
	DirectTrack          bool
	GatewayBaseURL       string
	DirectBaseURL        string
	DirectAPIKey         string
	DirectHeadersJSON    string
	StripNativeTools     bool
	// NativeSearchOff: a direct endpoint that is not Anthropic's API cannot run WebSearch's server tool; Claude does
	// not get WebSearch (the mount carries the web search plugin's tool instead, H11).
	NativeSearchOff bool
	MCPConfigPath   string
	// StrictMCPConfig (H12): pass --strict-mcp-config when Vantaloom unifies MCP servers (omitted if an enterprise
	// managed-mcp.json is present on the host, which forbids --strict-mcp-config).
	StrictMCPConfig bool
	// SettingsFilePath (H12): session-only --settings JSON file carrying skillOverrides to disable native user skills.
	SettingsFilePath string
	// PluginDir: a plugin loaded for this session only (--plugin-dir): Vantaloom's skills in official mode (G6).
	PluginDir string
	// SubagentEnvJSON: the conversation's sub-agent models as CLI environment (ANTHROPIC_DEFAULT_<ALIAS>_MODEL,
	// CLAUDE_CODE_SUBAGENT_MODEL), applied after the model defaults below; gateway track only (E6 D).
	SubagentEnvJSON string
}

type activeTurnState struct {
	seq                uint64
	isCompactTurn      bool
	sawTextDelta       bool
	sawThoughtDelta    bool
	emittedAnyText     bool
	lastAPIErrorText   string
	lastAPIErrorStatus int
	seenTools          map[string]string // toolUseID -> toolName
	doneCh             chan turnOutcome
	// agentTurnID: set on a turn the CLI started by itself (agent_turns.go); its result is reported, nobody waits on doneCh.
	agentTurnID string
	// goalAck: the text of this turn's `<synthetic>` /goal reply (goals.go): not an error, not echoed as the reply.
	goalAck string
}

type turnOutcome struct {
	cancelled bool
	isErr     bool
	errMsg    string
}

type controlReply struct {
	payload json.RawMessage
	isErr   bool
	errMsg  string
}

type claudeSession struct {
	id  string
	cwd string
	// tasks: the CLI's own background commands (background_tasks.go), guarded by mu.
	tasks map[string]*claudeTask
	// toolCommands: tool_use id -> its command line, until its task starts (background_tasks.go), guarded by mu.
	toolCommands map[string]string
	// liveMu orders a foreground command's live output before its tool result (task_output.go).
	liveMu     sync.Mutex
	addDirs    []string
	modelID    string
	modeID     string
	effort     string
	sysAppend  string
	mcpCfgPath string

	mu                sync.Mutex
	mp                *proc.ManagedProcess
	procCancel        context.CancelFunc
	stdinW            io.WriteCloser
	stdinMu           sync.Mutex
	stderrBuf         bytes.Buffer
	activeTurn        *activeTurnState
	turnSeq           uint64
	turnInFlight      bool
	drainingSeq       uint64
	drainSignal       chan struct{}
	lastContextUsed   uint64
	lastContextWindow uint64
	controlWaiters    map[string]chan controlReply
	initReply         chan controlReply // reply to this process's `initialize` (startInitialize)
	initTools         []string          // tool names from the CLI's system/init message
	initMcpServers    []acp.InspectMcpServer
	subagentTools     map[string]string // a running sub-agent's tool_use id -> tool name (subagent_frames.go)
	planTurn          bool              // the last turn switched the CLI to plan mode (plan_turn.go)
	// cliSessionID: the CLI's own session id (assigned on non-official tracks, or captured from stream-json on official).
	cliSessionID       string
	// resumeSessionID (L92): when an idle non-official subprocess is stopped between turns to switch to `--effort max`
	// or reset `--effort` back to default, the next ensureClaudeProcess resumes this same CLI session id seamlessly.
	resumeSessionID    string
	reportedNativeDirs []acp.NativeDirReport
	// waitingPermission: tool_use ids whose can_use_tool the host is deciding (a reflection forks only for those).
	waitingPermission map[string]bool
	// goal: the session's goal as last reported; goalTurnSeq / goalCallN: the turn its row belongs to and the row's
	// number; goalClearRequested: the user typed /goal clear in this turn (goals.go). Guarded by mu.
	goal               *acp.GoalSnapshot
	goalTurnSeq        uint64
	goalCallN          int
	goalClearRequested bool
	// taskInputs / planTasks: task calls waiting for their results and the session's task list (task_list.go), by mu.
	taskInputs map[string]json.RawMessage
	planTasks  []planTask
}

// Bridge serves standard ACP JSON-RPC upstream while driving `claude` / alias `stream-json` downstream.
type Bridge struct {
	opts    Options
	acpPeer *acp.Peer
	sessSeq atomic.Uint64
	reqSeq  atomic.Uint64

	directRelayOnce sync.Once
	directRelay     *directAnthropicRelay
	directRelayErr  error

	// clientForms: the client answers form `elicitation/create` (AskUserQuestion goes there);
	// clientInbox: it answers `_vantaloom/inbox/take` (user interjections, see inbox_hooks.go).
	clientForms atomic.Bool
	clientInbox atomic.Bool

	mu       sync.RWMutex
	gwURL    string
	sessions map[string]*claudeSession
}

func New(acpIn io.Reader, acpOut io.Writer, opts Options) *Bridge {
	b := &Bridge{
		opts: opts,
		acpPeer: acp.NewPeerWithOptions(acpIn, acpOut, acp.PeerOptions{
			MaxFrameBytes: acp.DefaultMaxFrameBytes,
		}),
		gwURL:    strings.TrimSpace(opts.GatewayBaseURL),
		sessions: make(map[string]*claudeSession),
	}
	b.registerACPHandlers()
	return b
}

func ServeStdio(ctx context.Context, opts Options) error {
	b := New(os.Stdin, os.Stdout, opts)
	defer b.Close()
	return b.acpPeer.Serve(ctx)
}

func (b *Bridge) ServeACP(ctx context.Context) error {
	return b.acpPeer.Serve(ctx)
}

func (b *Bridge) Close() {
	b.mu.Lock()
	all := make([]*claudeSession, 0, len(b.sessions))
	for _, s := range b.sessions {
		all = append(all, s)
	}
	b.sessions = make(map[string]*claudeSession)
	b.mu.Unlock()
	for _, s := range all {
		s.stopProcess()
	}
	if b.directRelay != nil {
		b.directRelay.Close()
	}
}

func (b *Bridge) ensureDirectRelay() (string, error) {
	b.directRelayOnce.Do(func() {
		b.directRelay, b.directRelayErr = startDirectAnthropicRelay(
			b.opts.DirectBaseURL,
			b.opts.DirectAPIKey,
			b.opts.DirectHeadersJSON,
		)
	})
	if b.directRelayErr != nil {
		return "", b.directRelayErr
	}
	if b.directRelay == nil {
		return "", errors.New("claude direct track requires a non-empty direct base URL")
	}
	return b.directRelay.BaseURL(), nil
}

func (s *claudeSession) markTurnStartedLocked(ts *activeTurnState) {
	s.activeTurn = ts
	s.turnInFlight = true
	s.drainingSeq = 0
	if s.drainSignal == nil {
		s.drainSignal = make(chan struct{})
	}
}

func (s *claudeSession) markTurnDrainedLocked() {
	s.turnInFlight = false
	s.drainingSeq = 0
	if s.drainSignal != nil {
		close(s.drainSignal)
		s.drainSignal = nil
	}
}

func (s *claudeSession) stopProcess() {
	s.mu.Lock()
	mp := s.mp
	cancel := s.procCancel
	stdinW := s.stdinW
	s.mp = nil
	s.procCancel = nil
	s.stdinW = nil
	s.markTurnDrainedLocked()
	if s.activeTurn != nil {
		select {
		case s.activeTurn.doneCh <- turnOutcome{isErr: true, errMsg: "claude session closed"}:
		default:
		}
		s.activeTurn = nil
	}
	s.failPendingControlRequestsLocked("claude session closed")
	s.mu.Unlock()

	if stdinW != nil {
		_ = stdinW.Close()
	}
	if cancel != nil {
		cancel()
	}
	if mp != nil {
		_ = mp.GracefulStop(450 * time.Millisecond)
	}
}

func (s *claudeSession) writeJSONLine(payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	s.stdinMu.Lock()
	defer s.stdinMu.Unlock()
	s.mu.Lock()
	w := s.stdinW
	s.mu.Unlock()
	if w == nil {
		return errors.New("claude stdin pipe is closed")
	}
	_, err = w.Write(raw)
	return err
}

type sessStderrSink struct{ s *claudeSession }

func (w sessStderrSink) Write(p []byte) (int, error) {
	w.s.mu.Lock()
	if w.s.stderrBuf.Len()+len(p) > 32*1024 {
		w.s.stderrBuf.Reset()
	}
	_, _ = w.s.stderrBuf.Write(p)
	w.s.mu.Unlock()
	return len(p), nil
}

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

func (s *claudeSession) hasRunningTasksLocked() bool {
	for _, tk := range s.tasks {
		if tk != nil && tk.info.Running {
			return true
		}
	}
	return false
}

func (b *Bridge) ensureClaudeProcess(s *claudeSession) error {
	s.mu.Lock()
	if s.mp != nil {
		s.mu.Unlock()
		return nil
	}
	resumeID := strings.TrimSpace(s.resumeSessionID)
	s.resumeSessionID = ""
	s.mu.Unlock()
	cmd, err := b.claudeCommand(s)
	if err != nil {
		return err
	}
	spawnArgs := cmd.args
	cliSessionID := ""
	if b.keepsSessionFile() {
		// L75 + L92: outside the official subscription the CLI keeps its session file in the conversation's own config
		// directory, so a danger reflection can fork it and a between-turn effort respawn can `--resume` it losslessly.
		if resumeID != "" {
			cliSessionID = resumeID
			spawnArgs = append(spawnArgs, "--resume", cliSessionID)
		} else {
			cliSessionID = newClaudeSessionUUID()
			spawnArgs = append(spawnArgs, "--session-id", cliSessionID)
		}
	} else {
		spawnArgs = append(spawnArgs, "--no-session-persistence")
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	pCtx, pCancel := context.WithCancel(context.Background())

	mp, err := proc.Start(pCtx, proc.Spec{
		Path:           cmd.bin,
		Args:           spawnArgs,
		Dir:            cmd.dir,
		Env:            cmd.env,
		AllowBreakaway: false,
		Stdin:          inR,
		Stdout:         outW,
		Stderr:         sessStderrSink{s: s},
	})
	if err != nil {
		pCancel()
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return fmt.Errorf("spawn claude/alias (%s): %w", b.opts.ClaudeExecutablePath, err)
	}

	s.mu.Lock()
	s.mp = mp
	s.procCancel = pCancel
	s.stdinW = inW
	s.cliSessionID = cliSessionID
	s.mu.Unlock()

	go func() {
		_ = mp.Wait()
		_ = outW.Close()
		_ = inR.Close()
		s.mu.Lock()
		s.mp = nil
		s.stdinW = nil
		stderrTail := strings.TrimSpace(s.stderrBuf.String())
		msg := "claude process exited"
		if stderrTail != "" {
			msg += ": " + stderrTail
		}
		s.markTurnDrainedLocked()
		ts := s.activeTurn
		s.activeTurn = nil
		s.failPendingControlRequestsLocked(msg)
		s.mu.Unlock()
		if ts != nil {
			select {
			case ts.doneCh <- turnOutcome{isErr: true, errMsg: msg}:
			default:
			}
		}
	}()

	go b.readClaudeStreamLoop(s, outR)
	b.startInitialize(s)
	b.syncNativeDirs(s)
	return nil
}

// keepsSessionFile: this launch's CLI writes its session file. Only outside the official subscription, where the
// launch sets a CLAUDE_CONFIG_DIR inside the conversation's runtime directory (reset at every launch): nothing lands
// in the user's ~/.claude, and a danger reflection can fork the session. The official subscription keeps
// --no-session-persistence (its auto mode is Claude's own; it never reflects through Vantaloom).
func (b *Bridge) keepsSessionFile() bool {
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
			// Direct endpoint: Claude keeps its own tools; the Vantaloom server lists only the supplementary ones
			// (cross-session orchestration…), gated by Vantaloom's harness — Claude does not ask again.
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
		// The conversation's sub-agent models (E6 D): after the defaults above, so they win.
		if raw := strings.TrimSpace(b.opts.SubagentEnvJSON); raw != "" {
			var subEnv []string
			if err := json.Unmarshal([]byte(raw), &subEnv); err != nil {
				return claudeCmd{}, fmt.Errorf("sub-agent model environment: %w", err)
			}
			env = append(env, subEnv...)
		}
		if mcpCfg != "" {
			// Vantaloom's tools are gated by its own harness (supervised exec, grants): Claude does not ask again.
			cliArgs = append(cliArgs, "--allowedTools", "mcp__vantaloom")
		}
		if b.opts.StripNativeTools {
			cliArgs = append(cliArgs, "--disallowedTools", strings.Join(claudeNativeWorkTools, ","))
		} else if mcpCfg != "" {
			// Native tools kept: Vantaloom only supplements, its tools that duplicate Claude's own are not offered.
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

// ambientClaudeHostEnvVars lists outer-session and Electron host variables that must be stripped before spawning
// `claude` so a Vantaloom kernel launched from inside a Claude Code terminal or desktop shell never collides with
// the outer session's Unix domain messaging socket or runs child Electron binaries as Node.js.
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
