package bridge

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// H8: a command's output is read from the file the CLI writes it to (under its temp dir, by CLI session and task
// id). A foreground command that runs a while puts its output into its tool call's row each second; once the
// tool's result came nothing follows it.
func TestClaudeCommandOutputFromItsTaskFile(t *testing.T) {
	t.Setenv("CLAUDE_CODE_TMPDIR", t.TempDir())
	dir := filepath.Join(claudeTempDir(), "D--work-repo", "cli-sess", "tasks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "fg1.output")
	if err := os.WriteFile(file, []byte("building\r\nstep 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	bridgeIn, clientOut := io.Pipe()
	clientIn, bridgeOut := io.Pipe()
	b := &Bridge{acpPeer: acp.NewPeer(bridgeIn, bridgeOut), sessions: map[string]*claudeSession{}}
	b.registerTaskHandlers()
	client := acp.NewPeer(clientIn, clientOut)
	type upd struct{ status, text string }
	var mu sync.Mutex
	var rows []upd
	client.OnNotify(acp.MethodSessionUpdate, func(_ context.Context, raw json.RawMessage) {
		var n struct {
			Update struct {
				SessionUpdate string          `json:"sessionUpdate"`
				ToolCallID    string          `json:"toolCallId"`
				Status        string          `json:"status"`
				RawOutput     json.RawMessage `json:"rawOutput"`
			} `json:"update"`
		}
		if json.Unmarshal(raw, &n) == nil && n.Update.SessionUpdate == "tool_call_update" && n.Update.ToolCallID == "toolu_fg" {
			var text string
			_ = json.Unmarshal(n.Update.RawOutput, &text)
			mu.Lock()
			rows = append(rows, upd{n.Update.Status, text})
			mu.Unlock()
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = b.acpPeer.Serve(ctx) }()
	go func() { _ = client.Serve(ctx) }()

	s := &claudeSession{id: "s1", activeTurn: &activeTurnState{seq: 1, seenTools: map[string]string{}}}
	b.sessions["s1"] = s
	b.handleClaudeFrame(s, []byte(`{"type":"assistant","message":{"model":"m","content":[{"type":"tool_use","id":"toolu_fg","name":"PowerShell","input":{"command":"npm run build"}}]}}`))
	b.handleClaudeFrame(s, []byte(`{"type":"system","subtype":"task_started","task_id":"fg1","tool_use_id":"toolu_fg","description":"Build","is_backgrounded":false,"task_type":"local_bash","session_id":"cli-sess"}`))

	waitFor := func(what string, ok func([]upd) bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			got := append([]upd(nil), rows...)
			mu.Unlock()
			if ok(got) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s: %+v", what, rows)
	}
	waitFor("live output in the row", func(r []upd) bool {
		return len(r) > 0 && r[len(r)-1].status == "in_progress" && r[len(r)-1].text == "building\nstep 1\n"
	})

	var out acp.AgentTaskOutputResult
	if err := client.Call(ctx, acp.MethodVantaloomTasksOutput, acp.AgentTaskOutputParams{SessionID: "s1", TaskID: "fg1"}, &out); err != nil || out.Text != "building\nstep 1\n" {
		t.Fatalf("tasks/output: %+v %v", out, err)
	}

	// The result comes; output written after it never reaches the row.
	b.handleClaudeFrame(s, []byte(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_fg","content":"built"}]}}`))
	_ = os.WriteFile(file, []byte("building\nstep 1\nstep 2\n"), 0o644)
	time.Sleep(1500 * time.Millisecond)
	mu.Lock()
	last := rows[len(rows)-1]
	mu.Unlock()
	if last.status != "completed" || strings.Contains(last.text, "step 2") {
		t.Fatalf("after the result: %+v", rows)
	}

	// The file the CLI names when a task ends wins; a missing file is said, not made up.
	gone, _ := json.Marshal(filepath.Join(t.TempDir(), "gone.output"))
	b.handleClaudeFrame(s, []byte(`{"type":"system","subtype":"task_notification","task_id":"fg1","tool_use_id":"toolu_fg","status":"completed","output_file":`+string(gone)+`}`))
	err := client.Call(ctx, acp.MethodVantaloomTasksOutput, acp.AgentTaskOutputParams{SessionID: "s1", TaskID: "fg1"}, &out)
	if err == nil || !strings.Contains(err.Error(), "gone.output") {
		t.Fatalf("missing file: %v", err)
	}
}

func TestClaudeTempDirForDarwinLinuxAndWindows(t *testing.T) {
	// macOS ignores TMPDIR and uses /tmp -> resolved symlink /private/tmp/claude-<uid>
	gotDarwin := claudeTempDirFor("darwin", "", "/var/folders/xx/T", 501, func(p string) (string, error) {
		if p == "/tmp" {
			return "/private/tmp", nil
		}
		return p, nil
	})
	if filepath.ToSlash(gotDarwin) != "/private/tmp/claude-501" {
		t.Fatalf("darwin temp dir = %q, want /private/tmp/claude-501", gotDarwin)
	}

	// Linux honors os.TempDir() ($TMPDIR, e.g. container / XDG / Termux tmp)
	gotLinux := claudeTempDirFor("linux", "", "/run/user/1000/tmp", 1000, nil)
	if filepath.ToSlash(gotLinux) != "/run/user/1000/tmp/claude-1000" {
		t.Fatalf("linux temp dir = %q, want /run/user/1000/tmp/claude-1000", gotLinux)
	}

	// Windows uses <os.TempDir()>\claude without uid suffix regardless of host OS running this test
	gotWin := claudeTempDirFor("windows", "", `C:\Users\Alice\AppData\Local\Temp`, -1, nil)
	if gotWin != `C:\Users\Alice\AppData\Local\Temp\claude` {
		t.Fatalf("windows temp dir = %q, want %q", gotWin, `C:\Users\Alice\AppData\Local\Temp\claude`)
	}

	// CLAUDE_CODE_TMPDIR wins on every platform
	gotOverride := claudeTempDirFor("darwin", "/custom/claude-tmp", "/var/folders/xx/T", 501, nil)
	if filepath.ToSlash(gotOverride) != "/custom/claude-tmp/claude-501" {
		t.Fatalf("CLAUDE_CODE_TMPDIR override = %q", gotOverride)
	}
}
