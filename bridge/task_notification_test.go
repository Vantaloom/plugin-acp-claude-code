package bridge

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

func TestTaskNotificationEnds(t *testing.T) {
	text := "<system-reminder>\nA background agent finished.\n<task-notification>\n<task-id>a1</task-id>\n<tool-use-id>toolu_bg1</tool-use-id>\n<status>completed</status>\n<summary>done</summary>\n</task-notification>\n<task-notification><tool-use-id>toolu_bg2</tool-use-id><status>killed</status></task-notification>\n</system-reminder>"
	asString, _ := json.Marshal(text)
	asBlocks, _ := json.Marshal([]map[string]string{{"type": "text", "text": text}})
	for name, content := range map[string]json.RawMessage{"string": asString, "blocks": asBlocks} {
		got := taskNotificationEnds(content)
		if got["toolu_bg1"] != "completed" || got["toolu_bg2"] != "killed" || len(got) != 2 {
			t.Fatalf("%s content: %v", name, got)
		}
	}
	plain, _ := json.Marshal([]map[string]any{{"type": "tool_result", "tool_use_id": "x", "content": "ok"}})
	if got := taskNotificationEnds(plain); len(got) != 0 {
		t.Fatalf("a tool result is no notification: %v", got)
	}
}

// The stream-json system/task_notification frame ends the mirror of its tool_use_id.
func TestSystemTaskNotificationEndsTheMirror(t *testing.T) {
	bridgeIn, clientOut := io.Pipe()
	clientIn, bridgeOut := io.Pipe()
	b := &Bridge{acpPeer: acp.NewPeer(bridgeIn, bridgeOut)}
	client := acp.NewPeer(clientIn, clientOut)
	got := make(chan map[string]any, 4)
	client.OnNotify(acp.MethodSessionUpdate, func(_ context.Context, raw json.RawMessage) {
		var p struct {
			Update map[string]any `json:"update"`
		}
		_ = json.Unmarshal(raw, &p)
		got <- p.Update
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = b.acpPeer.Serve(ctx) }()
	go func() { _ = client.Serve(ctx) }()

	s := &claudeSession{id: "s1"}
	b.handleClaudeFrame(s, []byte(`{"type":"system","subtype":"task_notification","task_id":"t1","tool_use_id":"toolu_bg","status":"completed","summary":"done"}`))
	select {
	case u := <-got:
		meta, _ := u["_meta"].(map[string]any)
		if meta[acp.MetaParentToolCallID] != "toolu_bg" || meta[acp.MetaSubagentEnded] != "completed" {
			t.Fatalf("update meta: %v", meta)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no update for the task notification")
	}
}
