package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

func TestClaudeBridgeCommandsAddPlanUnlessTheCLIHasOne(t *testing.T) {
	got := claudeBridgeCommands(claudeCommandsFromInit([]byte(`{"commands":[{"name":"review","description":"Review"}]}`)))
	if len(got) != 2 || got[1].Name != "plan" || acp.CommandTurnMode(got[1]) != acp.TurnModePlan {
		t.Fatalf("commands = %+v", got)
	}
	if got := claudeBridgeCommands(nil); len(got) != 1 || got[0].Name != "plan" {
		t.Fatalf("no CLI list = %+v", got)
	}
	own := claudeBridgeCommands(claudeCommandsFromInit([]byte(`{"commands":[{"name":"plan","description":"my plan skill"}]}`)))
	if len(own) != 1 || own[0].Description != "my plan skill" || acp.CommandTurnMode(own[0]) != "" {
		t.Fatalf("the CLI's own plan must win: %+v", own)
	}
}

// A /plan turn puts the CLI in plan mode; the first normal turn after it puts the conversation's own mode back;
// normal turns after that send nothing.
func TestPlanTurnSwitchesTheCLIModeAndBack(t *testing.T) {
	r, w := io.Pipe()
	s := &claudeSession{stdinW: w, modeID: "approval"}
	var mu sync.Mutex
	var sent []string
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			var frame struct {
				RequestID string `json:"request_id"`
				Request   struct {
					Subtype string `json:"subtype"`
					Mode    string `json:"mode"`
				} `json:"request"`
			}
			if json.Unmarshal(sc.Bytes(), &frame) != nil || frame.Request.Subtype != "set_permission_mode" {
				continue
			}
			mu.Lock()
			sent = append(sent, frame.Request.Mode)
			mu.Unlock()
			s.mu.Lock()
			ch := s.controlWaiters[frame.RequestID]
			s.mu.Unlock()
			if ch != nil {
				ch <- controlReply{payload: json.RawMessage(`{}`)}
			}
		}
	}()
	defer func() { _ = w.Close() }()

	b := &Bridge{}
	ctx := context.Background()
	steps := []struct {
		plan bool
		mode string
	}{{true, ""}, {false, ""}, {false, ""}, {true, ""}, {false, "unrestricted"}}
	for i, st := range steps {
		if st.mode != "" {
			s.mu.Lock()
			s.modeID = st.mode
			s.mu.Unlock()
		}
		if err := b.applyTurnPermissionMode(ctx, s, st.plan); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"plan", "acceptEdits", "plan", "bypassPermissions"}
	if strings.Join(sent, ",") != strings.Join(want, ",") {
		t.Fatalf("set_permission_mode sequence = %v, want %v", sent, want)
	}
}

func TestPlanModeToolsAreModeSwitches(t *testing.T) {
	for _, name := range []string{"ExitPlanMode", "EnterPlanMode"} {
		if k := classifyClaudeToolACPKind(name); k != "switch_mode" {
			t.Fatalf("%s kind = %q", name, k)
		}
	}
}
