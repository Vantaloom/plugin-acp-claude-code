package bridge

import (
	"context"
	"io"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

func TestClaudeNativeUUIDRollbackAndNoSidecarFiles(t *testing.T) {
	t.Parallel()

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer c2sW.Close()
	defer s2cW.Close()

	b := New(c2sR, s2cW, Options{OfficialTrack: true})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { _ = b.ServeACP(ctx) }()

	cliPeer := acp.NewPeer(s2cR, c2sW)
	go func() { _ = cliPeer.Serve(ctx) }()

	var initRes acp.InitializeResult
	if err := cliPeer.Call(ctx, acp.MethodInitialize, acp.InitializeParams{ProtocolVersion: acp.V1ProtocolVersion()}, &initRes); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if !initRes.AgentCapabilities.SupportsRollback() {
		t.Fatal("expected Claude bridge to advertise rollback capability")
	}
	if !b.keepsSessionFile() {
		t.Fatal("expected OfficialTrack to keep native Claude session file")
	}
	if b.supportsDangerReflection() {
		t.Fatal("OfficialTrack must NOT advertise Vantaloom danger reflection")
	}

	var newRes acp.SessionNewResult
	if err := cliPeer.Call(ctx, acp.MethodSessionNew, acp.SessionNewParams{Cwd: t.TempDir()}, &newRes); err != nil {
		t.Fatalf("session/new: %v", err)
	}
	s := b.getSession(newRes.SessionID)
	if s == nil {
		t.Fatal("session missing")
	}

	// Simulate two completed rounds with real Claude stream-json assistant UUIDs.
	s.mu.Lock()
	s.cliSessionID = "11111111-2222-4333-8444-555555555555"
	s.activeTurn = &activeTurnState{seq: 1, seenTools: map[string]string{}, doneCh: make(chan turnOutcome, 1)}
	s.mu.Unlock()
	b.handleClaudeFrame(s, []byte(`{"type":"assistant","uuid":"uuid-turn-1","session_id":"11111111-2222-4333-8444-555555555555","message":{"role":"assistant","content":[]}}`))
	s.mu.Lock()
	if s.activeTurn.lastAssistantUUID != "uuid-turn-1" {
		s.mu.Unlock()
		t.Fatalf("expected uuid-turn-1 captured from stream-json, got %q", s.activeTurn.lastAssistantUUID)
	}
	s.activeTurn = nil
	s.lastAssistantUUID = "uuid-turn-2"
	s.roundAnchors = []claudeRoundAnchor{
		{roundID: "r1", preAssistantUUID: "", postAssistantUUID: "uuid-turn-1"},
		{roundID: "r2", preAssistantUUID: "uuid-turn-1", postAssistantUUID: "uuid-turn-2"},
	}
	s.mu.Unlock()

	// 1. Inclusive rollback to r2 -> resumes at uuid-turn-1 via official --resume-session-at
	var rbRes acp.SessionRollbackResult
	if err := cliPeer.Call(ctx, acp.MethodSessionRollback, acp.SessionRollbackParams{
		SessionID: newRes.SessionID,
		RoundID:   "r2",
		Inclusive: true,
	}, &rbRes); err != nil {
		t.Fatalf("session/rollback r2: %v", err)
	}
	if !rbRes.Handled {
		t.Fatal("expected Handled=true for r2")
	}
	s.mu.Lock()
	gotSID, gotAt, gotAnchors := s.resumeSessionID, s.resumeAtUUID, len(s.roundAnchors)
	s.mu.Unlock()
	if gotSID != "11111111-2222-4333-8444-555555555555" || gotAt != "uuid-turn-1" || gotAnchors != 1 {
		t.Fatalf("unexpected rollback state: sid=%q at=%q anchors=%d", gotSID, gotAt, gotAnchors)
	}

	// 2. Inclusive rollback to r1 -> clears resumeSessionID/resumeAtUUID cleanly (fresh session)
	if err := cliPeer.Call(ctx, acp.MethodSessionRollback, acp.SessionRollbackParams{
		SessionID: newRes.SessionID,
		RoundID:   "r1",
		Inclusive: true,
	}, &rbRes); err != nil {
		t.Fatalf("session/rollback r1: %v", err)
	}
	if !rbRes.Handled {
		t.Fatal("expected Handled=true for r1")
	}
	s.mu.Lock()
	gotSID, gotAt, gotAnchors = s.resumeSessionID, s.resumeAtUUID, len(s.roundAnchors)
	s.mu.Unlock()
	if gotSID != "" || gotAt != "" || gotAnchors != 0 {
		t.Fatalf("expected clean reset on r1 inclusive rollback, got sid=%q at=%q anchors=%d", gotSID, gotAt, gotAnchors)
	}

	// 3. Unknown roundId -> fail closed (Handled: false)
	if err := cliPeer.Call(ctx, acp.MethodSessionRollback, acp.SessionRollbackParams{
		SessionID: newRes.SessionID,
		RoundID:   "r_unknown",
		Inclusive: true,
	}, &rbRes); err != nil {
		t.Fatalf("session/rollback unknown: %v", err)
	}
	if rbRes.Handled {
		t.Fatal("expected Handled=false for unknown roundId")
	}
}
