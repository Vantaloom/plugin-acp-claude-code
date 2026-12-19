package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// 审批模式 is the CLI's acceptEdits in every track: edits and filesystem commands inside the workspace run without
// asking, everything else comes to the host. The user's call (2026-12-10): approval means asking where it is unsafe,
// not clicking through every write and delete.
func TestApprovalModeIsTheCLIAcceptEdits(t *testing.T) {
	for _, official := range []bool{false, true} {
		if got := mapVantaloomModeToClaude("approval", official); got != "acceptEdits" {
			t.Fatalf("approval (official=%v) = %q, want acceptEdits", official, got)
		}
	}
	if got := mapVantaloomModeToClaude("auto", true); got != "auto" {
		t.Fatalf("official auto = %q, want the CLI's own auto", got)
	}
}

// Each native tool that writes or executes, asked through can_use_tool, reaches the host as a permission request of
// the kind the host's 审批模式 decides on (execute → the user, edit → approved by the host), and a rejection is
// passed back to the CLI as a deny.
func TestNativeWorkToolsReachTheHostApproval(t *testing.T) {
	bridgeIn, clientOut := io.Pipe()
	clientIn, bridgeOut := io.Pipe()
	b := &Bridge{acpPeer: acp.NewPeer(bridgeIn, bridgeOut)}
	client := acp.NewPeer(clientIn, clientOut)

	var mu sync.Mutex
	asked := map[string]string{}
	client.Handle(acp.MethodSessionRequestPermission, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.RequestPermissionParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		mu.Lock()
		asked[p.ToolCall.Title] = p.ToolCall.Kind
		mu.Unlock()
		return acp.RequestPermissionResult{Outcome: acp.PermissionOutcome{Outcome: "selected", OptionID: "reject_once"}}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = b.acpPeer.Serve(ctx) }()
	go func() { _ = client.Serve(ctx) }()

	cliIn, cliW := io.Pipe()
	s := &claudeSession{id: "sess-1", stdinW: cliW, activeTurn: &activeTurnState{seenTools: map[string]string{}}}
	replies := make(chan map[string]any, 16)
	go func() {
		sc := bufio.NewScanner(cliIn)
		for sc.Scan() {
			var frame struct {
				Response struct {
					Response map[string]any `json:"response"`
				} `json:"response"`
			}
			if json.Unmarshal(sc.Bytes(), &frame) == nil {
				replies <- frame.Response.Response
			}
		}
	}()

	want := map[string]string{
		"PowerShell": "execute", "Bash": "execute",
		"Write": "edit", "Edit": "edit", "MultiEdit": "edit", "NotebookEdit": "edit",
	}
	for tool := range want {
		line, _ := json.Marshal(map[string]any{
			"type":       "control_request",
			"request_id": "req-" + tool,
			"request": map[string]any{
				"subtype":     "can_use_tool",
				"tool_name":   tool,
				"tool_use_id": "toolu-" + tool,
				"input":       map[string]any{"command": "Remove-Item -Recurse notes"},
			},
		})
		b.handleControlRequest(s, line)
		select {
		case rep := <-replies:
			if rep["behavior"] != "deny" {
				t.Fatalf("%s: rejected by the host but the CLI got %+v", tool, rep)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no control_response written back to the CLI", tool)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for tool, kind := range want {
		if asked[tool] != kind {
			t.Fatalf("%s reached the host as %q, want %q (all: %v)", tool, asked[tool], kind, asked)
		}
	}
}

// L75: off the official subscription 自动模式 is the host's (JEV + auto approval), so the CLI asks for every command —
// its `default` mode, not acceptEdits (which would run rm / mv in the workspace without asking).
func TestHostAutoModeIsTheCLIDefault(t *testing.T) {
	if got := mapVantaloomModeToClaude("auto", false); got != "default" {
		t.Fatalf("host auto = %q, want default", got)
	}
}

// A rejection by the host's auto mode carries its reason: the CLI gets it as the deny message (written as the
// tool_use's tool_result, so the model reads why), and the request names the tool in _meta.toolName.
func TestHostRejectReasonBecomesTheDenyMessage(t *testing.T) {
	bridgeIn, clientOut := io.Pipe()
	clientIn, bridgeOut := io.Pipe()
	b := &Bridge{acpPeer: acp.NewPeer(bridgeIn, bridgeOut)}
	client := acp.NewPeer(clientIn, clientOut)
	const reason = "[REJECTED] 危险反思后认为不应该执行：会覆盖远端的提交"
	var askedName any
	client.Handle(acp.MethodSessionRequestPermission, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.RequestPermissionParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		askedName = p.ToolCall.Meta["toolName"]
		return acp.RejectWithReason("reject_once", reason), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = b.acpPeer.Serve(ctx) }()
	go func() { _ = client.Serve(ctx) }()

	cliIn, cliW := io.Pipe()
	s := &claudeSession{id: "sess-1", stdinW: cliW, activeTurn: &activeTurnState{seenTools: map[string]string{}}}
	replies := make(chan map[string]any, 1)
	go func() {
		sc := bufio.NewScanner(cliIn)
		for sc.Scan() {
			var frame struct {
				Response struct {
					Response map[string]any `json:"response"`
				} `json:"response"`
			}
			if json.Unmarshal(sc.Bytes(), &frame) == nil {
				replies <- frame.Response.Response
			}
		}
	}()
	line, _ := json.Marshal(map[string]any{
		"type": "control_request", "request_id": "req-1",
		"request": map[string]any{"subtype": "can_use_tool", "tool_name": "Bash", "tool_use_id": "toolu_1", "input": map[string]any{"command": "git push --force"}},
	})
	b.handleControlRequest(s, line)
	select {
	case rep := <-replies:
		if rep["behavior"] != "deny" || rep["message"] != reason {
			t.Fatalf("deny = %+v", rep)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no control_response")
	}
	if askedName != "Bash" {
		t.Fatalf("toolName in the request = %v", askedName)
	}
}
