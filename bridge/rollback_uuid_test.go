package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	if initRes.AgentCapabilities.SessionCapabilities["rollback"] == nil {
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

	// Two rounds, the first one's messages read from the stream.
	s.mu.Lock()
	s.cliSessionID = "11111111-2222-4333-8444-555555555555"
	s.noteRoundStartLocked("r1")
	s.activeTurn = &activeTurnState{seq: 1, seenTools: map[string]string{}, doneCh: make(chan turnOutcome, 1)}
	s.mu.Unlock()
	b.handleClaudeFrame(s, []byte(`{"type":"assistant","uuid":"uuid-turn-1","session_id":"11111111-2222-4333-8444-555555555555","message":{"role":"assistant","content":[]}}`))
	b.handleClaudeFrame(s, []byte(`{"type":"assistant","uuid":"uuid-api-error","is_api_error_message":true,"message":{"model":"<synthetic>","content":[{"type":"text","text":"API Error: 529"}]}}`))
	s.mu.Lock()
	s.activeTurn = nil
	s.noteRoundStartLocked("r2")
	s.head.uuid = "uuid-turn-2"
	s.mu.Unlock()

	rollback := func(round string, remaining int) bool {
		t.Helper()
		var res sessionRollbackResult
		if err := cliPeer.Call(ctx, methodSessionRollback, sessionRollbackParams{SessionID: newRes.SessionID, RoundID: round, Inclusive: true, RemainingRounds: remaining}, &res); err != nil {
			t.Fatalf("session/rollback %s: %v", round, err)
		}
		return res.Handled
	}

	// 1. r2 goes: back to the last real message of r1 (not to the CLI's own error message).
	if !rollback("r2", 1) {
		t.Fatal("expected Handled=true for r2")
	}
	s.mu.Lock()
	gotSID, gotAt, gotAnchors := s.cliSessionID, s.resumeAtUUID, len(s.roundAnchors)
	s.mu.Unlock()
	if gotSID != "11111111-2222-4333-8444-555555555555" || gotAt != "uuid-turn-1" || gotAnchors != 1 {
		t.Fatalf("unexpected rollback state: sid=%q at=%q anchors=%d", gotSID, gotAt, gotAnchors)
	}

	// 2. r1 goes while the conversation keeps earlier rounds: this session only knows them from r1's handoff.
	if rollback("r1", 3) {
		t.Fatal("rounds that stay were dropped with r1")
	}
	// With nothing before r1 the next prompt starts a new session.
	if !rollback("r1", 0) {
		t.Fatal("expected Handled=true for r1")
	}
	s.mu.Lock()
	gotSID, gotAt, gotAnchors = s.cliSessionID, s.resumeAtUUID, len(s.roundAnchors)
	s.mu.Unlock()
	if gotSID != "" || gotAt != "" || gotAnchors != 0 {
		t.Fatalf("expected clean reset on r1 inclusive rollback, got sid=%q at=%q anchors=%d", gotSID, gotAt, gotAnchors)
	}

	// 3. Unknown roundId -> fail closed (Handled: false)
	if rollback("r_unknown", 1) {
		t.Fatal("expected Handled=false for unknown roundId")
	}
}

const fakeClaudeRollbackEnv = "VTL_FAKE_CLAUDE_ROLLBACK_LOG"

// TestHelperFakeClaudeRollback re-executes the test binary as a real `claude` CLI subprocess over stdio.
// It logs every invocation's argv to VTL_FAKE_CLAUDE_ROLLBACK_LOG, verifies `--no-session-persistence` is
// NEVER passed, emits real `stream-json` assistant frames with deterministic UUIDs, and supports error turns.
func TestHelperFakeClaudeRollback(t *testing.T) {
	logPath := os.Getenv(fakeClaudeRollbackEnv)
	if logPath == "" {
		t.Skip("helper process")
	}
	args := os.Args
	if i := slices.Index(args, "--"); i >= 0 {
		args = args[i+1:]
	}
	if slices.Contains(args, "--no-session-persistence") {
		os.Stderr.WriteString("unexpected --no-session-persistence")
		os.Exit(11)
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = fmt.Fprintln(f, strings.Join(args, "\t"))
		_ = f.Close()
	}

	sid := ""
	if i := slices.Index(args, "--session-id"); i >= 0 && i+1 < len(args) {
		sid = args[i+1]
	} else if i := slices.Index(args, "--resume"); i >= 0 && i+1 < len(args) {
		sid = args[i+1]
	}
	if sid == "" {
		sid = "fake-sid"
	}

	// Emit init frame
	enc := json.NewEncoder(os.Stdout)
	_ = enc.Encode(map[string]any{
		"type":       "system",
		"subtype":    "init",
		"session_id": sid,
		"model":      "claude-sonnet-4-6",
	})

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	turnNum := 0
	project := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "work")
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var in map[string]any
		if json.Unmarshal([]byte(line), &in) != nil {
			continue
		}
		if in["type"] == "control_request" {
			reqID, _ := in["request_id"].(string)
			_ = enc.Encode(map[string]any{
				"type": "control_response",
				"response": map[string]any{
					"subtype":    "success",
					"request_id": reqID,
					"response":   map[string]any{},
				},
			})
			continue
		}
		if in["type"] != "user" {
			continue
		}
		turnNum++
		// Like the real CLI, the session file appears with the first prompt.
		_ = os.MkdirAll(project, 0o700)
		_ = os.WriteFile(filepath.Join(project, sid+".jsonl"), []byte("{}\n"), 0o600)
		uuid := fmt.Sprintf("uuid-%s-turn-%d", sid[:8], turnNum)
		if strings.Contains(line, "FAIL_THIS_TURN") {
			_ = enc.Encode(map[string]any{
				"type":       "result",
				"subtype":    "error_during_execution",
				"is_error":   true,
				"result":     "simulated upstream failure",
				"session_id": sid,
			})
			continue
		}
		_ = enc.Encode(map[string]any{
			"type":       "assistant",
			"uuid":       uuid,
			"session_id": sid,
			"message": map[string]any{
				"role":    "assistant",
				"content": []map[string]any{{"type": "text", "text": "ok " + uuid}},
			},
		})
		_ = enc.Encode(map[string]any{
			"type":       "result",
			"subtype":    "success",
			"is_error":   false,
			"result":     "ok",
			"session_id": sid,
		})
	}
	os.Exit(0)
}

func TestClaudeRollbackRealSubprocessE2E(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	logPath := filepath.Join(t.TempDir(), "claude-spawns.log")
	t.Setenv(fakeClaudeRollbackEnv, logPath)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("VTL_CLAUDE_PREFIX_ARGS", `["-test.run=^TestHelperFakeClaudeRollback$","--"]`)

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer c2sW.Close()
	defer s2cW.Close()

	b := New(c2sR, s2cW, Options{
		ClaudeExecutablePath: exe,
		OfficialTrack:        true,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	go func() { _ = b.ServeACP(ctx) }()

	cliPeer := acp.NewPeer(s2cR, c2sW)
	go func() { _ = cliPeer.Serve(ctx) }()

	var initRes acp.InitializeResult
	if err := cliPeer.Call(ctx, acp.MethodInitialize, acp.InitializeParams{ProtocolVersion: acp.V1ProtocolVersion()}, &initRes); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	cwd := t.TempDir()
	var newRes acp.SessionNewResult
	if err := cliPeer.Call(ctx, acp.MethodSessionNew, acp.SessionNewParams{Cwd: cwd}, &newRes); err != nil {
		t.Fatalf("session/new: %v", err)
	}
	sid := newRes.SessionID
	defer func() {
		if s := b.getSession(sid); s != nil {
			s.stopProcess()
		}
	}()

	// Turn 1 (r1) + Turn 2 (r2) on live subprocess #1
	var pr acp.SessionPromptResult
	if err := cliPeer.Call(ctx, acp.MethodSessionPrompt, acp.SessionPromptParams{
		SessionID: sid, Prompt: []acp.ContentBlock{acp.TextBlock("hello 1")}, Meta: map[string]any{"roundId": "r1"},
	}, &pr); err != nil {
		t.Fatalf("r1: %v", err)
	}
	if err := cliPeer.Call(ctx, acp.MethodSessionPrompt, acp.SessionPromptParams{
		SessionID: sid, Prompt: []acp.ContentBlock{acp.TextBlock("hello 2")}, Meta: map[string]any{"roundId": "r2"},
	}, &pr); err != nil {
		t.Fatalf("r2: %v", err)
	}

	// A failed round is the one people retry: it can be taken back too, and leaves the session where r2 ended.
	_ = cliPeer.Call(ctx, acp.MethodSessionPrompt, acp.SessionPromptParams{
		SessionID: sid, Prompt: []acp.ContentBlock{acp.TextBlock("FAIL_THIS_TURN")}, Meta: map[string]any{"roundId": "r_err"},
	}, &pr)
	var rbRes sessionRollbackResult
	if err := cliPeer.Call(ctx, methodSessionRollback, sessionRollbackParams{
		SessionID: sid, RoundID: "r_err", Inclusive: true, RemainingRounds: 2,
	}, &rbRes); err != nil || !rbRes.Handled {
		t.Fatalf("rollback of the failed round: res=%+v err=%v", rbRes, err)
	}

	// Rollback inclusive to r2 -> stops the CLI, the next one gets --resume <cliSID> --resume-session-at <uuid-turn-1>
	if err := cliPeer.Call(ctx, methodSessionRollback, sessionRollbackParams{
		SessionID: sid, RoundID: "r2", Inclusive: true, RemainingRounds: 1,
	}, &rbRes); err != nil || !rbRes.Handled {
		t.Fatalf("rollback r2: res=%+v err=%v", rbRes, err)
	}

	// Turn 2' spawns subprocess #2 with official --resume <cliSID> --resume-session-at <uuid-turn-1>
	if err := cliPeer.Call(ctx, acp.MethodSessionPrompt, acp.SessionPromptParams{
		SessionID: sid, Prompt: []acp.ContentBlock{acp.TextBlock("hello 2 retry")}, Meta: map[string]any{"roundId": "r2_prime"},
	}, &pr); err != nil {
		t.Fatalf("r2_prime: %v", err)
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read spawn log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 claude spawns (initial + post-rollback resume), got %d:\n%s", len(lines), string(rawLog))
	}
	spawn1 := strings.Split(lines[0], "\t")
	spawn2 := strings.Split(lines[1], "\t")
	origSID := ""
	if i := slices.Index(spawn1, "--session-id"); i >= 0 && i+1 < len(spawn1) {
		origSID = spawn1[i+1]
	}
	if origSID == "" {
		t.Fatalf("spawn1 missing --session-id: %v", spawn1)
	}
	if !slices.Contains(spawn2, "--resume") || !slices.Contains(spawn2, origSID) {
		t.Fatalf("spawn2 missing --resume %s: %v", origSID, spawn2)
	}
	wantAt := fmt.Sprintf("uuid-%s-turn-1", origSID[:8])
	if !slices.Contains(spawn2, "--resume-session-at") || !slices.Contains(spawn2, wantAt) {
		t.Fatalf("spawn2 missing --resume-session-at %s: %v", wantAt, spawn2)
	}
}
