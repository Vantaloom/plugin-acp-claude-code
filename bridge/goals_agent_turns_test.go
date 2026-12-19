package bridge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

type wireFrame struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func wireFrames(t *testing.T, out *bytes.Buffer) []wireFrame {
	t.Helper()
	var frames []wireFrame
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		var f wireFrame
		if err := json.Unmarshal(sc.Bytes(), &f); err != nil {
			t.Fatal(err)
		}
		frames = append(frames, f)
	}
	return frames
}

func updateIn(t *testing.T, f wireFrame) acp.NormalizedUpdate {
	t.Helper()
	if f.Method != acp.MethodSessionUpdate {
		t.Fatalf("want session/update, got %s", f.Method)
	}
	u, err := acp.ParseSessionUpdate(f.Params)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func goalIn(t *testing.T, u acp.NormalizedUpdate) acp.GoalSnapshot {
	t.Helper()
	if u.Meta["toolName"] != acp.GoalToolName {
		t.Fatalf("not a goal snapshot: %+v", u)
	}
	var g acp.GoalSnapshot
	if err := json.Unmarshal(u.RawInput, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func turnSession() *claudeSession {
	s := &claudeSession{id: "sess-1"}
	s.markTurnStartedLocked(&activeTurnState{seq: 1, seenTools: map[string]string{}, doneCh: make(chan turnOutcome, 1)})
	s.turnSeq = 1
	return s
}

// active_goal frames are goal snapshots of one row per turn: active with the evaluator's iterations and reason, and
// null after a goal = met.
func TestDecoderActiveGoalEmitsGoalSnapshot(t *testing.T) {
	var out bytes.Buffer
	b := &Bridge{acpPeer: acp.NewPeer(strings.NewReader(""), &out)}
	s := turnSession()
	b.handleClaudeFrame(s, []byte(`{"type":"active_goal","value":{"condition":"所有测试通过","iterations":2,"set_at":1,"tokens_at_start":0,"last_reason":"还有 1 个失败"}}`))
	b.handleClaudeFrame(s, []byte(`{"type":"active_goal","value":null}`))
	frames := wireFrames(t, &out)
	if len(frames) != 2 {
		t.Fatalf("frames: %d", len(frames))
	}
	first, second := updateIn(t, frames[0]), updateIn(t, frames[1])
	g1, g2 := goalIn(t, first), goalIn(t, second)
	if first.UpdateKind != "tool_call" || second.UpdateKind != "tool_call_update" || first.ToolCallID != second.ToolCallID {
		t.Fatalf("one row per turn: %s %s / %s %s", first.UpdateKind, first.ToolCallID, second.UpdateKind, second.ToolCallID)
	}
	if g1.Status != acp.GoalStatusActive || g1.Iterations != 2 || g1.LastReason != "还有 1 个失败" || g1.Objective != "所有测试通过" {
		t.Fatalf("active: %+v", g1)
	}
	if g2.Status != acp.GoalStatusComplete || g2.Objective != "所有测试通过" {
		t.Fatalf("met: %+v", g2)
	}
}

func TestDecoderActiveGoalNullAfterGoalClearIsCleared(t *testing.T) {
	var out bytes.Buffer
	b := &Bridge{acpPeer: acp.NewPeer(strings.NewReader(""), &out)}
	s := turnSession()
	b.noteGoalCommand(s, []acp.ContentBlock{acp.TextBlock("/goal 发布 0.3")})
	b.noteGoalCommand(s, []acp.ContentBlock{acp.TextBlock("/goal clear")})
	b.handleClaudeFrame(s, []byte(`{"type":"active_goal","value":null}`))
	frames := wireFrames(t, &out)
	if g := goalIn(t, updateIn(t, frames[0])); g.Status != acp.GoalStatusActive || g.Objective != "发布 0.3" {
		t.Fatalf("/goal: %+v", g)
	}
	if g := goalIn(t, updateIn(t, frames[1])); g.Status != acp.GoalStatusCleared || g.Objective != "发布 0.3" {
		t.Fatalf("/goal clear: %+v", g)
	}
	if len(frames) != 2 {
		t.Fatalf("an already cleared goal does not end again: %d frames", len(frames))
	}
}

// The CLI's `<synthetic>` reply to /goal is not an API error: a /goal turn with nothing else to say succeeds, and its
// result does not repeat the reply.
func TestSyntheticGoalAckIsNotAPIError(t *testing.T) {
	var out bytes.Buffer
	b := &Bridge{acpPeer: acp.NewPeer(strings.NewReader(""), &out)}
	s := turnSession()
	ts := s.activeTurn
	b.handleClaudeFrame(s, []byte(`{"type":"assistant","message":{"model":"<synthetic>","content":[{"type":"text","text":"Goal set: 所有测试通过"}]}}`))
	b.handleClaudeFrame(s, []byte(`{"type":"result","subtype":"success","is_error":false,"result":""}`))
	select {
	case got := <-ts.doneCh:
		if got.isErr {
			t.Fatalf("a /goal reply failed the turn: %+v", got)
		}
	default:
		t.Fatal("the turn did not end")
	}
	for _, f := range wireFrames(t, &out) {
		u := updateIn(t, f)
		if u.UpdateKind == "agent_message_chunk" {
			t.Fatalf("the /goal reply must not be echoed as the reply: %+v", u.Content)
		}
	}

	// A real API error stays one.
	out.Reset()
	s = turnSession()
	ts = s.activeTurn
	b.handleClaudeFrame(s, []byte(`{"type":"assistant","error":"rate_limit","message":{"model":"<synthetic>","content":[{"type":"text","text":"API Error: 429 rate limited"}]}}`))
	b.handleClaudeFrame(s, []byte(`{"type":"result","subtype":"success","is_error":false,"result":""}`))
	if got := <-ts.doneCh; !got.isErr || !strings.Contains(got.errMsg, "429") {
		t.Fatalf("an API error must still fail the turn: %+v", got)
	}
}

func TestTaskCreateUpdateEmitsWholePlan(t *testing.T) {
	var out bytes.Buffer
	b := &Bridge{acpPeer: acp.NewPeer(strings.NewReader(""), &out)}
	s := turnSession()
	frames := []string{
		`{"type":"assistant","message":{"model":"m","content":[{"type":"tool_use","id":"t1","name":"TaskCreate","input":{"subject":"写测试","description":"x"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"Task #1 created successfully: 写测试"}]},"tool_use_result":{"task":{"id":"1","subject":"写测试"}}}`,
		`{"type":"assistant","message":{"model":"m","content":[{"type":"tool_use","id":"t2","name":"TaskCreate","input":{"subject":"跑测试"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"Task #2 created successfully: 跑测试"}]}}`,
		`{"type":"assistant","message":{"model":"m","content":[{"type":"tool_use","id":"t3","name":"TaskUpdate","input":{"taskId":"1","status":"in_progress"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t3","content":"Updated task #1 status"}]}}`,
	}
	for _, f := range frames {
		b.handleClaudeFrame(s, []byte(f))
	}
	var plans [][]acp.PlanEntry
	for _, f := range wireFrames(t, &out) {
		if u := updateIn(t, f); u.UpdateKind == "plan" {
			plans = append(plans, u.PlanEntries)
		}
	}
	if len(plans) != 3 {
		t.Fatalf("a whole plan after each task call: %d", len(plans))
	}
	last := plans[2]
	if len(last) != 2 || last[0].Content != "写测试" || last[0].Status != "in_progress" || last[1].Content != "跑测试" || last[1].Status != "pending" {
		t.Fatalf("plan: %+v", last)
	}
}

func TestClassifyKindMcpResourceTools(t *testing.T) {
	for name, want := range map[string]string{
		"ListMcpResourcesTool": "read", "ReadMcpResourceTool": "read", "ReadMcpResourceDirTool": "read",
		"mcp__github__create_issue": "execute", "mcp__fs__read": "read", "ScheduleWakeup": "other", "ProposeGoal": "think",
	} {
		if got := classifyClaudeToolACPKind(name); got != want {
			t.Fatalf("%s: %s, want %s", name, got, want)
		}
	}
}

// A /loop wake-up announced by command_lifecycle opens the agent's own turn; its result ends it.
func TestCommandLifecycleWakeupStartsAgentTurn(t *testing.T) {
	var out bytes.Buffer
	b := &Bridge{acpPeer: acp.NewPeer(strings.NewReader(""), &out)}
	s := &claudeSession{id: "sess-1"}
	b.handleClaudeFrame(s, []byte(`{"type":"command_lifecycle","state":"started","wakeup_source":"loop_wakeup","scheduled_for":1}`))
	b.handleClaudeFrame(s, []byte(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"CI 绿了。"}}}`))
	b.handleClaudeFrame(s, []byte(`{"type":"result","subtype":"success","is_error":false,"result":"CI 绿了。"}`))
	frames := wireFrames(t, &out)
	if len(frames) != 3 {
		t.Fatalf("frames: %+v", frames)
	}
	var started acp.AgentTurnStartedParams
	if frames[0].Method != acp.MethodVantaloomAgentTurnStarted || json.Unmarshal(frames[0].Params, &started) != nil ||
		started.Trigger != acp.AgentTurnTriggerSchedule || started.SessionID != "sess-1" || started.TurnID == "" {
		t.Fatalf("agentStarted: %s %s", frames[0].Method, frames[0].Params)
	}
	if u := updateIn(t, frames[1]); u.UpdateKind != "agent_message_chunk" {
		t.Fatalf("the turn's output: %+v", u)
	}
	var ended acp.AgentTurnEndedParams
	if frames[2].Method != acp.MethodVantaloomAgentTurnEnded || json.Unmarshal(frames[2].Params, &ended) != nil ||
		ended.TurnID != started.TurnID || ended.StopReason != "end_turn" {
		t.Fatalf("agentEnded: %s %s", frames[2].Method, frames[2].Params)
	}
	if s.activeTurn != nil || s.turnInFlight {
		t.Fatal("the agent's turn must be over")
	}
}

// Output with no turn running is the CLI's own turn — no longer dropped; a Monitor event opens it as one.
func TestAssistantOutputWithoutTurnStartsAgentTurn(t *testing.T) {
	var out bytes.Buffer
	b := &Bridge{acpPeer: acp.NewPeer(strings.NewReader(""), &out)}
	s := &claudeSession{id: "sess-1"}
	b.handleClaudeFrame(s, []byte(`{"type":"user","message":{"role":"user","content":"<task-notification><task-id>m1</task-id><summary>ERROR in app.log</summary></task-notification>"}}`))
	b.handleClaudeFrame(s, []byte(`{"type":"assistant","message":{"model":"m","content":[{"type":"text","text":"看到报错了。"}]}}`))
	frames := wireFrames(t, &out)
	var started acp.AgentTurnStartedParams
	if len(frames) < 2 || frames[0].Method != acp.MethodVantaloomAgentTurnStarted || json.Unmarshal(frames[0].Params, &started) != nil ||
		started.Trigger != acp.AgentTurnTriggerMonitor || started.Detail != "ERROR in app.log" {
		t.Fatalf("agentStarted: %+v", frames)
	}
	found := false
	for _, f := range frames[1:] {
		if f.Method == acp.MethodSessionUpdate {
			if u := updateIn(t, f); u.UpdateKind == "agent_message_chunk" && u.Content != nil && u.Content.Text == "看到报错了。" {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("the reply of the CLI's own turn was dropped")
	}

	// A draining interrupted turn's late output is not a new turn.
	out.Reset()
	s2 := &claudeSession{id: "sess-2", turnInFlight: true}
	b.handleClaudeFrame(s2, []byte(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"late"}}}`))
	if out.Len() != 0 || s2.activeTurn != nil {
		t.Fatalf("draining frames opened a turn: %s", out.String())
	}
}
