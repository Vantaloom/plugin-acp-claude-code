package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"
)

// The reload flag becomes `control_request {subtype: "mcp_reconnect", serverName: "vantaloom"}` to the CLI (only when
// the Vantaloom MCP server is mounted), and the turn waits for the CLI's answer.
func TestReconnectVantaloomMCPSendsControlRequest(t *testing.T) {
	r, w := io.Pipe()
	s := &claudeSession{stdinW: w, mcpCfgPath: "cfg.json"}
	b := &Bridge{}
	got := make(chan map[string]any, 1)
	go func() {
		line, err := bufio.NewReader(r).ReadBytes('\n')
		if err != nil {
			return
		}
		var frame map[string]any
		_ = json.Unmarshal(line, &frame)
		got <- frame
		reqID, _ := frame["request_id"].(string)
		s.mu.Lock()
		ch := s.controlWaiters[reqID]
		s.mu.Unlock()
		ch <- controlReply{payload: json.RawMessage(`{}`)}
	}()
	if err := b.reconnectVantaloomMCP(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-got:
		req, _ := frame["request"].(map[string]any)
		if frame["type"] != "control_request" || req["subtype"] != "mcp_reconnect" || req["serverName"] != "vantaloom" {
			t.Fatalf("frame = %v", frame)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no control request written")
	}

	// Nothing mounted (official subscription): nothing to reconnect.
	idle := &claudeSession{}
	if err := b.reconnectVantaloomMCP(context.Background(), idle); err != nil {
		t.Fatal(err)
	}
}
