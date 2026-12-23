package bridge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

// hostTools plays Vantaloom's MCP mount: a command and a memory tool; a call runs onCall while the CLI waits for the result.
type hostTools struct {
	mu     sync.Mutex
	metas  []json.RawMessage
	onCall func(meta map[string]any)
	// alwaysLoad: in front of the model from the first request, as the gateway mount without native tools is.
	alwaysLoad bool
}

func (m *hostTools) mount(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Meta json.RawMessage `json:"_meta"`
			} `json:"params"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&q) != nil {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var result any
		switch q.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "vantaloom", "version": "1"}}
		case "tools/list":
			schema := map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}}
			result = map[string]any{"tools": []any{
				map[string]any{"name": "vantaloom_exec", "description": "run a command", "inputSchema": schema},
				map[string]any{"name": "vantaloom_memory", "description": "look up memory", "inputSchema": schema},
			}}
		case "tools/call":
			var meta map[string]any
			_ = json.Unmarshal(q.Params.Meta, &meta)
			m.mu.Lock()
			m.metas = append(m.metas, q.Params.Meta)
			onCall := m.onCall
			m.mu.Unlock()
			if onCall != nil {
				onCall(meta)
			}
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "ran"}}}
		default:
			if len(q.ID) == 0 {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": q.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": q.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	cfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"vantaloom": map[string]any{"type": "http", "url": srv.URL, "alwaysLoad": m.alwaysLoad}}})
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The host decides about its own tools while the CLI waits for the MCP result. The CLI names the call in the request's
// _meta, and the reflection on that call is answered.
func TestRealCLIReflectsOnAHostToolCall(t *testing.T) {
	tools := &hostTools{}
	model := newScriptedModel(t, nil)
	h := startRealCLI(t, model, func(o *Options) { o.MCPConfigPath, o.StripNativeTools = tools.mount(t), true })
	called := false
	model.setNext(func(req modelRequest) modelReply {
		switch {
		case strings.Contains(req.texts[len(req.texts)-1], "THINK-AGAIN"):
			return modelReply{text: "<DangerDecision>keep</DangerDecision>"}
		case !called:
			called = true
			return modelReply{text: "running it", calls: []modelCall{{"mcp__vantaloom__vantaloom_exec", map[string]any{"command": "echo hi"}}}}
		}
		return modelReply{text: "done"}
	})
	ask := func(id string) acp.DangerReflectionResult {
		var res acp.DangerReflectionResult
		if err := h.tryCall(acp.MethodVantaloomDangerReflection, acp.DangerReflectionParams{SessionID: h.sid, ToolCallID: id, Question: "THINK-AGAIN"}, &res); err != nil {
			res.Error = err.Error()
		}
		return res
	}
	var id string
	var during acp.DangerReflectionResult
	tools.onCall = func(meta map[string]any) {
		id, _ = meta["claudecode/toolUseId"].(string)
		during = ask(id)
	}
	h.mustPrompt("r1", "run the command")
	if id == "" {
		t.Fatalf("the CLI does not name the call: _meta %s", tools.metas)
	}
	if !strings.Contains(fmt.Sprint(h.updatesOf("tool_call")), id) {
		t.Fatalf("%s is not the id the flow shows", id)
	}
	if !strings.Contains(during.Text, "keep") || during.Error != "" || during.Unsupported != "" {
		t.Fatalf("reflection during the call: %+v", during)
	}
	if after := ask(id); after.Unsupported == "" {
		t.Fatalf("a finished call was reflected on: %+v", after)
	}
}
