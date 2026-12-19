package bridge

import (
	"context"
	"encoding/json"
	"testing"
)

func TestInitializeRequestRegistersInboxHooksOnlyWhenClientTakesInbox(t *testing.T) {
	b := &Bridge{}
	if _, ok := b.initializeRequest()["hooks"]; ok {
		t.Fatal("no inbox client: no hooks")
	}
	b.clientInbox.Store(true)
	raw, _ := json.Marshal(b.initializeRequest())
	var req struct {
		Subtype string `json:"subtype"`
		Hooks   map[string][]struct {
			HookCallbackIDs []string `json:"hookCallbackIds"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatal(err)
	}
	if req.Subtype != "initialize" {
		t.Fatalf("subtype = %q", req.Subtype)
	}
	if got := req.Hooks["PostToolUse"]; len(got) != 1 || got[0].HookCallbackIDs[0] != hookCallbackInboxStep {
		t.Fatalf("PostToolUse = %+v", got)
	}
	if got := req.Hooks["Stop"]; len(got) != 1 || got[0].HookCallbackIDs[0] != hookCallbackInboxEnd {
		t.Fatalf("Stop = %+v", got)
	}
}

func TestHookCallbackSkipsSubagentsAndIdleSessions(t *testing.T) {
	b := &Bridge{}
	b.clientInbox.Store(true)
	s := &claudeSession{id: "s"}
	// Sub-agent hooks never take the inbox (and must not reach the peer, which is nil here).
	out := b.hookCallbackOutput(context.Background(), s, hookCallbackInboxStep, json.RawMessage(`{"agent_id":"a1","hook_event_name":"PostToolUse"}`))
	if len(out) != 0 {
		t.Fatalf("subagent out = %+v", out)
	}
	// No running turn: nothing to take (no peer call either).
	out = b.hookCallbackOutput(context.Background(), s, hookCallbackInboxEnd, json.RawMessage(`{"hook_event_name":"Stop"}`))
	if len(out) != 0 {
		t.Fatalf("idle out = %+v", out)
	}
}
