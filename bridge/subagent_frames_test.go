package bridge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

func decodedUpdates(t *testing.T, out *bytes.Buffer) []acp.NormalizedUpdate {
	t.Helper()
	var updates []acp.NormalizedUpdate
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		var env struct {
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		u, err := acp.ParseSessionUpdate(env.Params)
		if err != nil {
			t.Fatal(err)
		}
		updates = append(updates, u)
	}
	return updates
}

// A sub-agent's frames (parent_tool_use_id set) are forwarded tagged with the dispatching tool call and leave the
// main turn alone; its partial stream events and its plain-text prompt are not forwarded.
func TestSubagentFramesAreTaggedWithTheDispatchingToolCall(t *testing.T) {
	var out bytes.Buffer
	b := &Bridge{acpPeer: acp.NewPeer(strings.NewReader(""), &out)}
	s := &claudeSession{id: "sess-1", activeTurn: &activeTurnState{seenTools: map[string]string{}}}

	frames := []string{
		`{"type":"user","parent_tool_use_id":"toolu_A","message":{"role":"user","content":"List the Go modules."}}`,
		`{"type":"stream_event","parent_tool_use_id":"toolu_A","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Look"}}}`,
		`{"type":"assistant","parent_tool_use_id":"toolu_A","message":{"model":"m","content":[{"type":"thinking","thinking":"plan"},{"type":"text","text":"Looking around."},{"type":"tool_use","id":"toolu_B","name":"Glob","input":{"pattern":"**/go.mod"}}]}}`,
		`{"type":"user","parent_tool_use_id":"toolu_A","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_B","content":"a/go.mod"}]}}`,
	}
	for _, f := range frames {
		b.handleClaudeFrame(s, []byte(f))
	}
	updates := decodedUpdates(t, &out)
	var kinds []string
	for _, u := range updates {
		if u.ParentToolCallID() != "toolu_A" {
			t.Fatalf("%s is not tagged with the dispatching tool call: %+v", u.UpdateKind, u.Meta)
		}
		kinds = append(kinds, u.UpdateKind)
	}
	if got := strings.Join(kinds, ","); got != "agent_thought_chunk,agent_message_chunk,tool_call,tool_call_update" {
		t.Fatalf("updates = %s", got)
	}
	if updates[3].Meta["toolName"] != "Glob" || string(updates[3].RawOutput) != `"a/go.mod"` {
		t.Fatalf("tool result = %+v / %s", updates[3].Meta, updates[3].RawOutput)
	}
	if s.activeTurn.emittedAnyText || s.activeTurn.sawTextDelta || len(s.activeTurn.seenTools) != 0 {
		t.Fatal("a sub-agent's frames must not touch the main turn")
	}
}

func TestClaudeSubagentReportTakesTheIndentedReport(t *testing.T) {
	result := "  <tools-used-before-summary>PowerShell</tools-used-before-summary>\n  \n" +
		"[Subagent hand-back] The text below is the final report of a subagent. The report follows:\n" +
		"  Directory listing:\n  \n  | Type | Name |\n  |---|---|\n  | File | note.md |\n  \n  Total files: **1**.\n" +
		"agentId: ae84c83067dca8817 (use SendMessage with to: 'ae84c83067dca8817' to continue this agent)\n" +
		"<usage>subagent_tokens: 21569\ntool_uses: 1</usage>"
	want := "Directory listing:\n\n| Type | Name |\n|---|---|\n| File | note.md |\n\nTotal files: **1**."
	if got := claudeSubagentReport(result); got != want {
		t.Fatalf("report = %q", got)
	}
	if got := claudeSubagentReport("plain tool output"); got != "" {
		t.Fatalf("unframed output must not become a report, got %q", got)
	}
}

func TestSubagentNotificationUsage(t *testing.T) {
	for _, tc := range []struct {
		child  bool
		tokens string
		want   int
	}{
		{true, "23829", 1}, {true, "0", 0}, {false, "23829", 0},
	} {
		var out bytes.Buffer
		b := &Bridge{acpPeer: acp.NewPeer(strings.NewReader(""), &out)}
		s := &claudeSession{id: "main", runningSubagents: map[string]string{}}
		if tc.child {
			s.runningSubagents["dispatch"] = ""
		}
		b.handleClaudeFrame(s, []byte(`{"type":"system","subtype":"task_notification","task_id":"task","tool_use_id":"dispatch","status":"completed","usage":{"total_tokens":`+tc.tokens+`}}`))
		n := 0
		for _, u := range decodedUpdates(t, &out) {
			if u.UpdateKind == "usage_update" {
				if u.ParentToolCallID() != "dispatch" || u.UsedTokens != 23829 {
					t.Fatalf("wrong usage %+v", u)
				}
				n++
			}
		}
		if n != tc.want || s.lastContextUsed != 0 {
			t.Fatalf("usage leaked or missing: %+v %d", tc, n)
		}
	}
}
