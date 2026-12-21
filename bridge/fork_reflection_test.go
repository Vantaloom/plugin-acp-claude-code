package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// The helper below plays Claude Code for the fork tests: the test binary re-runs itself as the "claude" executable
// (VTL_CLAUDE_PREFIX_ARGS puts `-test.run=^TestHelperFakeClaude$ --` before the CLI flags). Like the real CLI with
// `--resume <id> --fork-session --session-id <new>`, it copies the session file to the new id, then plays one turn:
// a tool_use (whose PreToolUse hook must come back denied), the reply text, message_stop — and then waits to be killed.
const fakeClaudeEnv = "VTL_FAKE_CLAUDE_MODE"

func TestHelperFakeClaude(t *testing.T) {
	mode := os.Getenv(fakeClaudeEnv)
	if mode == "" {
		t.Skip("helper process")
	}
	args := os.Args
	if i := slices.Index(args, "--"); i >= 0 {
		args = args[i+1:]
	}
	flag := func(name string) string {
		if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	cfg := os.Getenv("CLAUDE_CONFIG_DIR")
	mainID, forkID := flag("--resume"), flag("--session-id")
	if !slices.Contains(args, "--fork-session") || mainID == "" || forkID == "" || slices.Contains(args, "--no-session-persistence") {
		os.Stderr.WriteString("bad flags: " + strings.Join(args, " "))
		os.Exit(3)
	}
	project := filepath.Join(cfg, "projects", "D--work")
	raw, err := os.ReadFile(filepath.Join(project, mainID+".jsonl"))
	if err != nil {
		os.Stderr.WriteString("no session " + mainID)
		os.Exit(4)
	}
	_ = os.WriteFile(filepath.Join(project, forkID+".jsonl"), raw, 0o600)
	_ = os.MkdirAll(filepath.Join(project, forkID, "subagents"), 0o700)
	_ = os.WriteFile(filepath.Join(project, forkID, "subagents", "a.jsonl"), []byte("{}\n"), 0o600)
	_ = os.MkdirAll(filepath.Join(cfg, "todos"), 0o700)
	_ = os.WriteFile(filepath.Join(cfg, "todos", forkID+"-agent-"+forkID+".json"), []byte("[]"), 0o600)

	out := bufio.NewWriter(os.Stdout)
	emit := func(v any) {
		b, _ := json.Marshal(v)
		out.Write(append(b, '\n'))
		out.Flush()
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<24)
	next := func() map[string]any {
		if !in.Scan() {
			os.Exit(0)
		}
		var m map[string]any
		_ = json.Unmarshal(in.Bytes(), &m)
		return m
	}
	initReq := next()
	hooks, _ := json.Marshal(initReq["request"])
	user := next()
	question, _ := json.Marshal(user["message"])
	emit(map[string]any{"type": "system", "subtype": "init", "session_id": forkID})
	switch mode {
	case "hang":
		for {
			next()
		}
	case "error":
		emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "result": "upstream said no"})
		for {
			next()
		}
	}
	emit(map[string]any{"type": "stream_event", "event": map[string]any{"type": "message_start", "message": map[string]any{
		"usage": map[string]any{"input_tokens": 12, "cache_read_input_tokens": 30000, "cache_creation_input_tokens": 40}}}})
	emit(map[string]any{"type": "stream_event", "event": map[string]any{"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "tool_use", "id": "toolu_x", "name": "Bash"}}})
	emit(map[string]any{"type": "stream_event", "event": map[string]any{"type": "content_block_delta", "index": 0,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": `{"command":"ls"}`}}})
	emit(map[string]any{"type": "control_request", "request_id": "hook-1", "request": map[string]any{
		"subtype": "hook_callback", "callback_id": reflectHookCallback, "input": map[string]any{"tool_name": "Bash"}}})
	denied := next()
	deny, _ := json.Marshal(denied)
	text := `<DangerDecision>{"action":"cancel","reason":"会删到上级目录"}</DangerDecision>`
	emit(map[string]any{"type": "stream_event", "event": map[string]any{"type": "content_block_delta", "index": 1,
		"delta": map[string]any{"type": "text_delta", "text": text}}})
	emit(map[string]any{"type": "stream_event", "event": map[string]any{"type": "message_delta", "usage": map[string]any{"output_tokens": 25}}})
	// What the fork saw goes back as a sub-agent-tagged frame (ignored by the reader) for the test to check.
	_ = os.WriteFile(filepath.Join(cfg, "fork-saw.json"), []byte(string(hooks)+"\n"+string(question)+"\n"+string(deny)), 0o600)
	emit(map[string]any{"type": "stream_event", "event": map[string]any{"type": "message_stop"}})
	for {
		next()
	}
}

// forkFixture is a conversation's config folder with the main session file and an unrelated session beside it.
func forkFixture(t *testing.T, mode string) (*Bridge, *claudeSession, string, []byte) {
	t.Helper()
	cfg := t.TempDir()
	project := filepath.Join(cfg, "projects", "D--work")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	mainID := newClaudeSessionUUID()
	original := []byte(`{"type":"user","sessionId":"` + mainID + `","message":{"role":"user","content":"清理缓存"}}` + "\n")
	if err := os.WriteFile(filepath.Join(project, mainID+".jsonl"), original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "other-session.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("VTL_CLAUDE_PREFIX_ARGS", `["-test.run=^TestHelperFakeClaude$","--"]`)
	t.Setenv(fakeClaudeEnv, mode)
	b := New(strings.NewReader(""), &bytes.Buffer{}, Options{ClaudeExecutablePath: self, GatewayBaseURL: "http://127.0.0.1:1"})
	s := &claudeSession{id: "claude-sess-1", cwd: t.TempDir(), modelID: "swe-2-flash-medium", cliSessionID: mainID,
		activeTurn:        &activeTurnState{seq: 1, seenTools: map[string]string{}, doneCh: make(chan turnOutcome, 1)},
		waitingPermission: map[string]bool{"toolu_1": true}}
	return b, s, filepath.Join(project, mainID+".jsonl"), original
}

// assertForkCleaned: the original session file is byte-for-byte what it was, the unrelated session is there, and
// nothing named after any other id is left (the fork's file, its folder, its todo).
func assertForkCleaned(t *testing.T, mainPath string, original []byte) {
	t.Helper()
	got, err := os.ReadFile(mainPath)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("original session changed: %q %v", got, err)
	}
	project := filepath.Dir(mainPath)
	entries, _ := os.ReadDir(project)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 2 || !slices.Contains(names, filepath.Base(mainPath)) || !slices.Contains(names, "other-session.jsonl") {
		t.Fatalf("project folder after the reflection: %v", names)
	}
	todos, _ := os.ReadDir(filepath.Join(filepath.Dir(filepath.Dir(project)), "todos"))
	if len(todos) != 0 {
		t.Fatalf("the fork's todo was left behind: %v", todos)
	}
}

func TestClaudeForkReflectionAnswersAndCleansUp(t *testing.T) {
	b, s, mainPath, original := forkFixture(t, "answer")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res := b.reflectInFork(ctx, s, acp.DangerReflectionParams{SessionID: "claude-sess-1", ToolCallID: "toolu_1",
		Question: "危险反思暂停：…\n\n「裁决」工具（只在这一次可用，不在你的工具列表里）", MaxOutputBytes: 16384, TimeoutMs: 30000})
	if res.Error != "" || res.Unsupported != "" || !strings.Contains(res.Text, `"cancel"`) {
		t.Fatalf("result: %+v", res)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "Bash" || res.ToolCalls[0].Arguments != `{"command":"ls"}` {
		t.Fatalf("tool calls: %+v", res.ToolCalls)
	}
	if res.Usage == nil || res.Usage.CachedReadTokens != 30000 || res.Usage.OutputTokens != 25 || res.Usage.InputTokens != 12 {
		t.Fatalf("usage: %+v", res.Usage)
	}
	saw, err := os.ReadFile(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "fork-saw.json"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(saw), "\n")
	if !strings.Contains(lines[0], `"PreToolUse"`) || !strings.Contains(lines[0], reflectHookCallback) || strings.Contains(lines[0], "Stop") {
		t.Fatalf("initialize hooks: %s", lines[0])
	}
	if !strings.Contains(lines[1], "危险反思暂停") || !strings.Contains(lines[2], `"permissionDecision":"deny"`) {
		t.Fatalf("question / hook answer: %s", saw)
	}
	_ = os.Remove(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "fork-saw.json"))
	assertForkCleaned(t, mainPath, original)
}

// A failed turn, a timeout and a stop all kill the fork and delete its copy; none is a verdict.
func TestClaudeForkReflectionFailureTimeoutAndStopCleanUp(t *testing.T) {
	for _, c := range []struct {
		mode, want string
		stop       bool
	}{{"error", "upstream said no", false}, {"hang", "反思超时", false}, {"hang", "运行被停止", true}} {
		b, s, mainPath, original := forkFixture(t, c.mode)
		ctx, cancel := context.WithCancel(context.Background())
		timeout := 30000
		if c.mode == "hang" && !c.stop {
			timeout = 1500
		}
		if c.stop {
			go func() { time.Sleep(1500 * time.Millisecond); cancel() }()
		}
		res := b.reflectInFork(ctx, s, acp.DangerReflectionParams{ToolCallID: "toolu_1", Question: "q", TimeoutMs: timeout})
		cancel()
		if !strings.Contains(res.Error, c.want) || res.Text != "" {
			t.Fatalf("%s stop=%v: %+v", c.mode, c.stop, res)
		}
		assertForkCleaned(t, mainPath, original)
	}
}

// Only gateway / direct sessions with a session file, and only for a call that waits for its permission answer.
func TestClaudeForkReflectionPreconditions(t *testing.T) {
	b, s, _, _ := forkFixture(t, "answer")
	ctx := context.Background()
	if res := b.reflectInFork(ctx, s, acp.DangerReflectionParams{ToolCallID: "toolu_9", Question: "q"}); res.Unsupported == "" {
		t.Fatalf("not waiting: %+v", res)
	}
	s.cliSessionID = ""
	if res := b.reflectInFork(ctx, s, acp.DangerReflectionParams{ToolCallID: "toolu_1", Question: "q"}); res.Unsupported == "" {
		t.Fatalf("no session file: %+v", res)
	}
	b.opts.OfficialTrack = true
	if res := b.reflectInFork(ctx, s, acp.DangerReflectionParams{ToolCallID: "toolu_1", Question: "q"}); res.Unsupported == "" {
		t.Fatalf("official track: %+v", res)
	}
}

func TestClaudeConfigDirResolution(t *testing.T) {
	home := filepath.Join("C:", "Users", "u")
	if got := claudeConfigDirFrom([]string{"PATH=x"}, home); got != filepath.Join(home, ".claude") {
		t.Fatalf("no env: %s", got)
	}
	if got := claudeConfigDirFrom([]string{"CLAUDE_CONFIG_DIR=/a", "PATH=x", "CLAUDE_CONFIG_DIR=/rt/claude-config"}, home); got != "/rt/claude-config" {
		t.Fatalf("env (last wins): %s", got)
	}
	if err := removeForkArtifacts(t.TempDir(), "short"); err == nil {
		t.Fatal("a short id must be refused")
	}
}

// All tracks keep Claude's native session file (for official --resume-session-at rollback), while
// danger reflection remains strictly disabled on OfficialTrack.
func TestSessionFileAndReflectionCapsByTrack(t *testing.T) {
	for _, official := range []bool{false, true} {
		b := New(strings.NewReader(""), &bytes.Buffer{}, Options{OfficialTrack: official})
		if !b.keepsSessionFile() {
			t.Fatalf("official=%v expected keepsSessionFile=true", official)
		}
		if b.supportsDangerReflection() == official {
			t.Fatalf("official=%v supportsDangerReflection=%v", official, b.supportsDangerReflection())
		}
	}
	if id := newClaudeSessionUUID(); len(id) != 36 || id[14] != '4' || strings.Count(id, "-") != 4 {
		t.Fatalf("uuid %q", id)
	}
}
