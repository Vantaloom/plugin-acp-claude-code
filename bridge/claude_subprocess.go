// Package bridge implements a pure-Go, zero-Node.js ACP v1 <-> `claude` (or user-configured launch alias)
// `--input-format stream-json --output-format stream-json` bridge:
//   - The CLI keeps its own session file (the gateway / direct tracks in the conversation's own CLAUDE_CONFIG_DIR,
//     reset at every launch): a retry, a rollback and a CLI that had to be started again go on in that session
//     (session_rollback.go), danger reflections fork it (fork_reflection.go).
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
	// ModelWindows: model id -> context window, of the conversation's models whose window is known (model_window.go).
	ModelWindows map[string]uint64
}

type activeTurnState struct {
	seq                uint64
	isCompactTurn      bool
	gatewayRetriesHTTP bool
	sawTextDelta       bool
	sawThoughtDelta    bool
	emittedAnyText     bool
	lastAPIErrorText   string
	lastAPIErrorStatus int
	seenTools          map[string]string // toolUseID -> toolName
	finishedTools      map[string]bool   // the ones whose result is back
	doneCh             chan turnOutcome
	// agentTurnID: set on a turn the CLI started by itself (agent_turns.go); its result is reported, nobody waits on doneCh.
	agentTurnID string
	// goalAck: the text of this turn's `<synthetic>` /goal reply (goals.go): not an error, not echoed as the reply.
	goalAck string
	// compaction: what the CLI reported about the /compact this turn is (compaction.go).
	compaction *compactionResult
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
	resolvedModel     string // the model that answered last, by the CLI's name for it
	controlWaiters    map[string]chan controlReply
	initReply         chan controlReply // reply to this process's `initialize` (startInitialize)
	initTools         []string          // tool names from the CLI's system/init message
	initMcpServers    []acp.InspectMcpServer
	subagentTools     map[string]string // a running sub-agent's tool_use id -> tool name (subagent_frames.go)
	runningSubagents  map[string]string // the sub-agents at work: dispatching tool_use id -> the last thing it said
	planTurn          bool              // the last turn switched the CLI to plan mode (plan_turn.go)
	// cliSessionID: the CLI's own session id (assigned on non-official tracks, or captured from stream-json on official).
	cliSessionID string
	// A CLI that stopped (another effort, a crash, a turn that would not end) goes on with the same session when it is
	// started again; resumeAtUUID: from this message on (a rollback). head / roundAnchors: session_rollback.go.
	resumeAtUUID       string
	head               sessionPosition
	roundAnchors       []claudeRoundAnchor
	reportedNativeDirs []acp.NativeDirReport
	// waitingPermission: tool_use ids whose can_use_tool the host is deciding (fork_reflection.go).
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
	// pendingCompaction waits for its summary frame; stepNotes: assistant frame uuid -> the tool call it holds
	// (compaction.go). Guarded by mu.
	pendingCompaction *compactionReport
	stepNotes         map[string]string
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

func (s *claudeSession) hasRunningTasksLocked() bool {
	if len(s.runningSubagents) > 0 {
		return true
	}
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
	resumeID, resumeAt, hadMessages := s.cliSessionID, s.resumeAtUUID, s.head.uuid != ""
	s.stderrBuf.Reset()
	s.mu.Unlock()
	if resumeID != "" && sessionFile(b.sessionConfigDir(), resumeID) == "" {
		if hadMessages {
			return fmt.Errorf("Claude Code 的会话记录 %s 不见了，接不上之前的上下文", resumeID)
		}
		resumeID = "" // no prompt reached it: there is nothing to go on from
	}
	cmd, err := b.claudeCommand(s)
	if err != nil {
		return err
	}
	spawnArgs := cmd.args
	cliSessionID := resumeID
	if resumeID != "" {
		spawnArgs = append(spawnArgs, "--resume", resumeID)
		if resumeAt != "" {
			spawnArgs = append(spawnArgs, "--resume-session-at", resumeAt)
		}
	} else {
		cliSessionID = newClaudeSessionUUID()
		spawnArgs = append(spawnArgs, "--session-id", cliSessionID)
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
	s.resumeAtUUID = ""
	s.pendingCompaction = nil
	s.mu.Unlock()

	go func() {
		_ = mp.Wait()
		_ = outW.Close()
		_ = inR.Close()
		s.mu.Lock()
		if s.mp != mp {
			s.mu.Unlock()
			return // stopped on purpose; another process may already be running a turn
		}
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
		b.endLostTasks(s)
		if ts != nil {
			select {
			case ts.doneCh <- turnOutcome{isErr: true, errMsg: msg}:
			default:
			}
		}
	}()

	go b.readClaudeStreamLoop(s, mp, outR)
	b.startInitialize(s)
	b.syncNativeDirs(s)
	return nil
}
