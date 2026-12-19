package bridge

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

// G7: the CLI's background commands are kept per session from its frames (the sequence Claude Code 2.1.341 sends,
// recorded against a fake model): the command line comes from the dispatching tool_use, the description is its
// purpose; task_updated / task_notification end it; sub-agent tasks are not commands and are left out.
func TestClaudeBackgroundCommandsAreTracked(t *testing.T) {
	bridgeIn, clientOut := io.Pipe()
	clientIn, bridgeOut := io.Pipe()
	b := &Bridge{acpPeer: acp.NewPeer(bridgeIn, bridgeOut)}
	client := acp.NewPeer(clientIn, clientOut)
	client.OnNotify(acp.MethodSessionUpdate, func(context.Context, json.RawMessage) {})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = b.acpPeer.Serve(ctx) }()
	go func() { _ = client.Serve(ctx) }()

	s := &claudeSession{id: "s1"}
	frames := []string{
		`{"type":"assistant","message":{"model":"m","content":[{"type":"tool_use","id":"toolu_short","name":"PowerShell","input":{"command":"ping -n 4 127.0.0.1","description":"Short ping","run_in_background":true}},{"type":"tool_use","id":"toolu_long","name":"PowerShell","input":{"command":"ping -n 600 127.0.0.1","description":"Long ping","run_in_background":true}}]}}`,
		`{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"b1","task_type":"local_bash","description":"Short ping"}]}`,
		`{"type":"system","subtype":"task_started","task_id":"b1","tool_use_id":"toolu_short","description":"Short ping","is_backgrounded":true,"task_type":"local_bash"}`,
		`{"type":"system","subtype":"task_started","task_id":"b2","tool_use_id":"toolu_long","description":"Long ping","is_backgrounded":true,"task_type":"local_bash"}`,
		`{"type":"system","subtype":"task_started","task_id":"a1","task_type":"local_agent","description":"Explore"}`,
	}
	for _, f := range frames {
		b.handleClaudeFrame(s, []byte(f))
	}
	tasks := s.taskList()
	if len(tasks) != 2 || tasks[0].ID != "b1" || tasks[0].Command != "ping -n 4 127.0.0.1" || tasks[0].Purpose != "Short ping" || !tasks[0].Running ||
		tasks[1].Command != "ping -n 600 127.0.0.1" {
		t.Fatalf("tracked: %+v", tasks)
	}

	// The short one ends by itself (while idle), the long one is stopped.
	for _, f := range []string{
		`{"type":"system","subtype":"task_updated","task_id":"b1","patch":{"status":"completed","end_time":1}}`,
		`{"type":"system","subtype":"task_notification","task_id":"b1","tool_use_id":"toolu_short","status":"completed","summary":"done"}`,
		`{"type":"system","subtype":"task_updated","task_id":"b2","patch":{"status":"killed","end_time":2}}`,
	} {
		b.handleClaudeFrame(s, []byte(f))
	}
	tasks = s.taskList()
	if tasks[0].Running || tasks[0].Status != "completed" || tasks[1].Running || tasks[1].Status != "stopped" || tasks[1].EndedAtUnixMs == 0 {
		t.Fatalf("ended: %+v", tasks)
	}

	// A foreground command that runs a while is a task too (is_backgrounded false): not listed, and a later
	// background_tasks_changed does not end it; listed there, it went to the background.
	b.handleClaudeFrame(s, []byte(`{"type":"assistant","message":{"model":"m","content":[{"type":"tool_use","id":"toolu_fg","name":"PowerShell","input":{"command":"ping -n 8 127.0.0.1"}}]}}`))
	b.handleClaudeFrame(s, []byte(`{"type":"system","subtype":"task_started","task_id":"f1","tool_use_id":"toolu_fg","description":"Foreground ping","is_backgrounded":false,"task_type":"local_bash"}`))
	b.handleClaudeFrame(s, []byte(`{"type":"system","subtype":"background_tasks_changed","tasks":[]}`))
	if n := len(s.taskList()); n != 2 {
		t.Fatalf("a foreground command is not listed: %+v", s.taskList())
	}
	b.handleClaudeFrame(s, []byte(`{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"f1","task_type":"local_bash"}]}`))
	if got := s.taskList(); len(got) != 3 || got[2].ID != "f1" || !got[2].Running || got[2].Command != "ping -n 8 127.0.0.1" {
		t.Fatalf("sent to the background: %+v", got)
	}
	b.handleClaudeFrame(s, []byte(`{"type":"system","subtype":"task_notification","task_id":"f1","tool_use_id":"toolu_fg","status":"completed"}`))

	// A task the CLI no longer lists as running has ended even without its own end frame.
	b.handleClaudeFrame(s, []byte(`{"type":"assistant","message":{"model":"m","content":[{"type":"tool_use","id":"toolu_3","name":"Bash","input":{"command":"npm run dev"}}]}}`))
	b.handleClaudeFrame(s, []byte(`{"type":"system","subtype":"task_started","task_id":"b3","tool_use_id":"toolu_3","description":"Dev server","task_type":"local_bash"}`))
	b.handleClaudeFrame(s, []byte(`{"type":"system","subtype":"background_tasks_changed","tasks":[]}`))
	for _, task := range s.taskList() {
		if task.Running {
			t.Fatalf("still running: %+v", task)
		}
	}
}
