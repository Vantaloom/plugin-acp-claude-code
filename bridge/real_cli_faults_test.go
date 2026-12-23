package bridge

import (
	"strings"
	"testing"
)

// The model behind the CLI fails in the middle of a task. What passes by itself is ridden out, the rest ends the round
// with a readable reason, and the next round still has everything done so far.
func TestRealCLIUpstreamFaults(t *testing.T) {
	overloaded := modelReply{status: 529, errMsg: "overloaded"}
	for _, tc := range []struct {
		name    string
		direct  bool // without the gateway, whose own retries come first
		reply   modelReply
		times   int
		wantErr string // "": the round goes through
	}{
		{name: "reply cut off once", reply: modelReply{text: "half a sent", cut: true}, times: 1},
		{name: "reply always cut off", reply: modelReply{text: "half a sent", cut: true}, times: 99, wantErr: "连接断了"},
		{name: "empty reply", reply: modelReply{empty: true}, times: 1},
		{name: "context too long", reply: modelReply{status: 400, errMsg: "prompt is too long: 250000 tokens > 200000 maximum"}, times: 1},
		{name: "overloaded behind the gateway", reply: overloaded, times: 99, wantErr: "HTTP 529"},
		{name: "overloaded for a while, behind the gateway", reply: overloaded, times: 4},
		{name: "overloaded for a while, no gateway", direct: true, reply: overloaded, times: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := newScriptedModel(t, says("ok"))
			h := startRealCLI(t, model, func(o *Options) {
				if tc.direct {
					o.GatewayBaseURL, o.DirectTrack, o.DirectBaseURL, o.DirectAPIKey = "", true, model.srv.URL, "k"
				}
			})
			files := h.bigFiles(1)
			h.mustPrompt("r1", "first ALPHA")
			step, failed := 0, 0
			model.setNext(func(modelRequest) modelReply {
				if step++; step == 1 {
					return modelReply{text: "step", calls: []modelCall{{"Read", map[string]any{"file_path": files[0]}}}}
				}
				if failed < tc.times {
					failed++
					return tc.reply
				}
				return modelReply{text: "recovered"}
			})
			_, err := h.prompt("r2", "work BETA")
			switch {
			case tc.wantErr == "" && (err != nil || !strings.Contains(h.replies(), "recovered")):
				t.Fatalf("the round did not go through: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("the round ended with %v, want %q", err, tc.wantErr)
			}
			model.setNext(says("ok"))
			h.mustPrompt("r3", "go on")
			if !model.last().contains("file 1 line 5") {
				t.Fatal("the next round lost what was done before the failure")
			}
		})
	}
}
