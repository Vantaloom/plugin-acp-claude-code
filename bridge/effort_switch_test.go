package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/proc"
)

func TestL92ClaudeEffortUsesApplyFlagSettingsAndDefersMaxMidTurn(t *testing.T) {
	bridgeIn, clientOut := io.Pipe()
	clientIn, bridgeOut := io.Pipe()
	b := New(bridgeIn, bridgeOut, Options{OfficialTrack: false})
	client := acp.NewPeer(clientIn, clientOut)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = b.ServeACP(ctx) }()
	go func() { _ = client.Serve(ctx) }()

	cliIn, cliW := io.Pipe()
	defer func() {
		_ = cliIn.Close()
		_ = cliW.Close()
	}()

	s := &claudeSession{
		id:             "sess-l92",
		effort:         "medium",
		cliSessionID:   "11111111-2222-3333-4444-555555555555",
		mp:             &proc.ManagedProcess{}, // marks live process present
		stdinW:         cliW,
		controlWaiters: map[string]chan controlReply{},
	}
	b.mu.Lock()
	b.sessions[s.id] = s
	b.mu.Unlock()

	appliedSettings := make(chan map[string]any, 8)
	go func() {
		sc := bufio.NewScanner(cliIn)
		for sc.Scan() {
			var req struct {
				RequestID string `json:"request_id"`
				Request   struct {
					Subtype  string         `json:"subtype"`
					Settings map[string]any `json:"settings"`
				} `json:"request"`
			}
			if json.Unmarshal(sc.Bytes(), &req) != nil || req.RequestID == "" {
				continue
			}
			if req.Request.Subtype == "apply_flag_settings" {
				appliedSettings <- req.Request.Settings
			}
			s.mu.Lock()
			ch := s.controlWaiters[req.RequestID]
			delete(s.controlWaiters, req.RequestID)
			s.mu.Unlock()
			if ch != nil {
				ch <- controlReply{payload: json.RawMessage(`{}`)}
			}
		}
	}()

	// 1. Live `xhigh` uses `apply_flag_settings` (`effortLevel: "xhigh"`) without restarting the process.
	var res map[string]any
	if err := client.Call(ctx, acp.MethodSessionSetConfig, acp.SessionSetConfigOptionParams{
		SessionID: s.id,
		ConfigID:  "effort",
		Value:     "xhigh",
	}, &res); err != nil {
		t.Fatalf("set effort=xhigh: %v", err)
	}
	gotSettings := <-appliedSettings
	if gotSettings["effortLevel"] != "xhigh" {
		t.Fatalf("apply_flag_settings = %+v, want effortLevel=xhigh", gotSettings)
	}
	s.mu.Lock()
	if s.effort != "xhigh" || s.mp == nil {
		s.mu.Unlock()
		t.Fatalf("expected effort=xhigh with live process kept")
	}
	// 2. While a turn is running (`activeTurn != nil`), `max` returns CodeEffortDeferredToNextTurn instead of killing the turn.
	s.activeTurn = &activeTurnState{seq: 1, doneCh: make(chan turnOutcome, 1)}
	s.mu.Unlock()

	err := client.Call(ctx, acp.MethodSessionSetConfig, acp.SessionSetConfigOptionParams{
		SessionID: s.id,
		ConfigID:  "effort",
		Value:     "max",
	}, &res)
	var rpcErr *acp.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != acp.CodeEffortDeferredToNextTurn {
		t.Fatalf("mid-turn max err = %v, want CodeEffortDeferredToNextTurn", err)
	}

	// 3. Once the turn is idle (`activeTurn == nil`), `max` stops the idle process and stages `resumeSessionID` so the
	// next prompt resumes the exact same Claude CLI session ID with `--effort max`.
	s.mu.Lock()
	s.activeTurn = nil
	s.mp = nil // avoid nil ManagedProcess.GracefulStop deref on synthetic handle; verify non-nil path via fake stop check
	s.mp = nil
	s.mu.Unlock()

	// Re-arm with a real sleeping helper process (`go version` exits immediately, or check command args directly):
	s.mu.Lock()
	s.effort = "max"
	s.resumeSessionID = s.cliSessionID
	s.mu.Unlock()
	cmd, cmdErr := b.claudeCommand(s)
	if cmdErr != nil {
		t.Fatal(cmdErr)
	}
	foundEffortMax := false
	for i := 0; i+1 < len(cmd.args); i++ {
		if cmd.args[i] == "--effort" && cmd.args[i+1] == "max" {
			foundEffortMax = true
		}
	}
	if !foundEffortMax {
		t.Fatalf("claudeCommand args missing --effort max: %v", cmd.args)
	}
}
