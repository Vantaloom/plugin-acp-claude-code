package bridge

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

const subTask = "SUBTASK-7"

// isSub: the request comes from the sub-agent (its prompt is the dispatching call's).
func isSub(r modelRequest) bool {
	return len(r.texts) > 0 && strings.Contains(strings.Join(r.texts[:min(2, len(r.texts))], ""), subTask) && !strings.Contains(r.raw, "MAIN-TASK")
}

// dispatches is a main turn that hands one task to a sub-agent and then answers; extra are more Agent arguments.
func dispatches(extra map[string]any, sub func(modelRequest) modelReply) func(modelRequest) modelReply {
	sent := false
	return func(r modelRequest) modelReply {
		if isSub(r) {
			return sub(r)
		}
		if !sent {
			sent = true
			args := map[string]any{"description": "helper", "prompt": subTask + " look around", "subagent_type": "general-purpose"}
			maps.Copy(args, extra)
			return modelReply{text: "asking a helper", calls: []modelCall{{"Agent", args}}}
		}
		return modelReply{text: "main done"}
	}
}

// subagentLog is what the host was told about the sub-agent, in order: "say …", "call …", "result …", "used N", "end …".
func (h *realCLI) subagentLog() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, u := range h.updates {
		meta, _ := u["_meta"].(map[string]any)
		if meta[acp.MetaParentToolCallID] == nil {
			continue
		}
		content, _ := u["content"].(map[string]any)
		switch {
		case meta[acp.MetaSubagentEnded] != nil:
			out = append(out, fmt.Sprint("end ", meta[acp.MetaSubagentEnded]))
		case u["sessionUpdate"] == "agent_message_chunk":
			out = append(out, fmt.Sprint("say ", content["text"]))
		case u["sessionUpdate"] == "tool_call":
			out = append(out, fmt.Sprint("call ", u["title"]))
		case u["sessionUpdate"] == "tool_call_update":
			out = append(out, fmt.Sprint("result ", u["status"]))
		case u["sessionUpdate"] == "usage_update":
			out = append(out, "used")
		}
	}
	return out
}

func (h *realCLI) waitSubagentEnd(want string) {
	h.t.Helper()
	for range 100 {
		if log := h.subagentLog(); len(log) > 0 && strings.HasPrefix(log[len(log)-1], "end ") {
			if got := log[len(log)-1]; got != "end "+want || strings.Count(strings.Join(log, "|"), "end ") != 1 {
				h.t.Fatalf("the sub-agent ended as %q, want %q: %v", got, want, log)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.t.Fatalf("the end of the sub-agent was never reported: %v", h.subagentLog())
}

// A sub-agent has the tools and folders of its caller, and the host sees its words, calls, tokens and end — whether the
// CLI ran it in the background (its default) or the call waited for it.
func TestRealCLISubagentIsVisible(t *testing.T) {
	for _, background := range []bool{true, false} {
		t.Run(fmt.Sprintf("background=%v", background), func(t *testing.T) {
			model := newScriptedModel(t, nil)
			tools := &hostTools{alwaysLoad: true}
			shared := t.TempDir()
			h := startRealCLI(t, model, func(o *Options) { o.MCPConfigPath = tools.mount(t) })
			h.newSession("approve", shared)
			h.onPermission = func(p acp.RequestPermissionParams) string {
				t.Errorf("asked for %s %s", p.ToolCall.Title, p.ToolCall.RawInput)
				return "reject_once"
			}
			file := filepath.Join(shared, "note.txt")
			if err := os.WriteFile(file, []byte("SHARED-NOTE"), 0o600); err != nil {
				t.Fatal(err)
			}
			step := 0
			var sub []modelRequest
			model.setNext(dispatches(map[string]any{"run_in_background": background}, func(r modelRequest) modelReply {
				sub = append(sub, r)
				if step++; step == 1 {
					return modelReply{text: "reading", calls: []modelCall{{"Read", map[string]any{"file_path": file}}}}
				}
				return modelReply{text: "sub done"}
			}))
			h.mustPrompt("r1", "MAIN-TASK")
			h.waitSubagentEnd("completed")
			got := strings.Join(h.subagentLog(), "|")
			for _, want := range []string{"used", "say reading", "call Read", "result completed", "say sub done"} {
				if !strings.Contains(got, want) {
					t.Errorf("the host never saw %q: %s", want, got)
				}
			}
			if strings.Count(got, "say sub done") != 1 {
				t.Errorf("the report is not there once: %s", got)
			}
			if len(sub) < 2 || !sub[1].contains("SHARED-NOTE") {
				t.Error("the sub-agent could not read the conversation's other folder")
			}
			if !hasTool(sub[0], "mcp__vantaloom__vantaloom_memory") {
				t.Errorf("the sub-agent has no Vantaloom tools: %v", sub[0].tools)
			}
		})
	}
}

func TestRealCLISubagentFailureIsVisible(t *testing.T) {
	for _, background := range []bool{true, false} {
		t.Run(fmt.Sprintf("background=%v", background), func(t *testing.T) {
			model := newScriptedModel(t, nil)
			h := startRealCLI(t, model, nil)
			model.setNext(dispatches(map[string]any{"run_in_background": background}, func(modelRequest) modelReply {
				return modelReply{status: 400, errMsg: "sub upstream says no"}
			}))
			h.mustPrompt("r1", "MAIN-TASK")
			h.waitSubagentEnd("failed")
			if got := strings.Join(h.subagentLog(), "|"); !strings.Contains(got, "sub upstream says no") {
				t.Fatalf("the reason is missing: %s", got)
			}
		})
	}
}

// Stopping the turn stops the sub-agent it waits for; a CLI that dies takes the background ones with it.
func TestRealCLISubagentStopIsVisible(t *testing.T) {
	for _, background := range []bool{true, false} {
		t.Run(fmt.Sprintf("background=%v", background), func(t *testing.T) {
			model := newScriptedModel(t, nil)
			h := startRealCLI(t, model, nil)
			files := h.bigFiles(1)
			hold := make(chan struct{})
			defer close(hold)
			step, waiting := 0, make(chan struct{})
			model.setNext(dispatches(map[string]any{"run_in_background": background}, func(modelRequest) modelReply {
				if step++; step == 1 {
					return modelReply{text: "reading", calls: []modelCall{{"Read", map[string]any{"file_path": files[0]}}}}
				}
				if step == 2 {
					close(waiting)
				}
				return modelReply{text: "never", hold: hold}
			}))
			go func() {
				<-waiting
				time.Sleep(200 * time.Millisecond)
				if !background {
					_ = h.peer.Notify(acp.MethodSessionCancel, acp.SessionCancelParams{SessionID: h.sid})
				}
			}()
			if _, err := h.prompt("r1", "MAIN-TASK"); err != nil {
				t.Fatal(err)
			}
			if background {
				<-waiting
				s := h.b.getSession(h.sid)
				s.mu.Lock()
				mp := s.mp
				s.mu.Unlock()
				_ = mp.KillTree()
			}
			h.waitSubagentEnd(map[bool]string{true: "killed", false: "stopped"}[background])
			model.setNext(says("ok"))
			h.mustPrompt("r2", "next")
		})
	}
}
