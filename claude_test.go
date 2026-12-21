package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"vantaloom.dev/plugins/acp-claude-code/bridge"
	"vantaloom.dev/plugins/acp-claude-code/transcript"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// TestMain intercepts `--mock-claude-cli` when the test binary spawns itself as a fake `claude` CLI
// speaking Anthropic's `--input-format stream-json --output-format stream-json` NDJSON wire protocol!
func TestMain(m *testing.M) {
	if slices.Contains(os.Args, "--mock-claude-cli") {
		runMockClaudeStreamJSONCLI()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runMockClaudeStreamJSONCLI() {
	if slices.Contains(os.Args, "--no-session-persistence") {
		_, _ = os.Stderr.WriteString("unexpected --no-session-persistence\n")
		os.Exit(2)
	}
	if !slices.Contains(os.Args, "--session-id") && !slices.Contains(os.Args, "--resume") {
		_, _ = os.Stderr.WriteString("missing --session-id or --resume\n")
		os.Exit(2)
	}
	if os.Getenv("MOCK_ASSERT_NO_BASE_URL") == "1" && os.Getenv("ANTHROPIC_BASE_URL") != "" {
		_, _ = os.Stderr.WriteString("official track leaked ANTHROPIC_BASE_URL!\n")
		os.Exit(3)
	}

	var outMu sync.Mutex
	enc := json.NewEncoder(os.Stdout)
	writeOut := func(v any) {
		outMu.Lock()
		defer outMu.Unlock()
		_ = enc.Encode(v)
	}

	var interruptChMu sync.Mutex
	var slowTurnInterrupt chan struct{}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var env map[string]any
		if json.Unmarshal([]byte(line), &env) != nil {
			continue
		}
		typ, _ := env["type"].(string)
		switch typ {
		case "control_request":
			reqID, _ := env["request_id"].(string)
			reqBody, _ := env["request"].(map[string]any)
			subtype, _ := reqBody["subtype"].(string)
			switch subtype {
			case "initialize":
				writeOut(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response": map[string]any{
							"models": []map[string]any{
								{
									"value":       "claude-sonnet-live-pulled",
									"displayName": "Claude Sonnet (Pulled Live)",
									"description": "Pulled dynamically from agent CLI",
									"isDefault":   true,
									// L87: ModelInfo's levels (sdk coreSchemas.ts); the opus row has none.
									"supportsEffort":        true,
									"supportedEffortLevels": []string{"low", "medium", "high", "xhigh", "max"},
								},
								{
									"value":       "claude-opus-live-pulled",
									"displayName": "Claude Opus (Pulled Live)",
								},
							},
						},
					},
				})
			case "set_model":
				modelVal, _ := reqBody["model"].(string)
				if modelVal == "invalid-model-xyz" {
					writeOut(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "error",
							"request_id": reqID,
							"error":      "Unsupported model: invalid-model-xyz",
						},
					})
					continue
				}
				writeOut(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{},
					},
				})
			case "interrupt":
				interruptChMu.Lock()
				ch := slowTurnInterrupt
				slowTurnInterrupt = nil
				interruptChMu.Unlock()
				if ch != nil {
					close(ch)
				}
				writeOut(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{},
					},
				})
			default:
				writeOut(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{},
					},
				})
			}

		case "user":
			msgObj, _ := env["message"].(map[string]any)
			var promptTxt string
			hasImage := false
			hasResource := false
			if arr, ok := msgObj["content"].([]any); ok {
				for _, blk := range arr {
					if m, _ := blk.(map[string]any); m != nil {
						if m["type"] == "image" {
							hasImage = true
						}
						if t, _ := m["text"].(string); t != "" {
							promptTxt += t
							if strings.Contains(t, "<attached_resource") {
								hasResource = true
							}
						}
					}
				}
			}

			if strings.Contains(promptTxt, "SLOW_CANCEL_TARGET") {
				intCh := make(chan struct{})
				interruptChMu.Lock()
				slowTurnInterrupt = intCh
				interruptChMu.Unlock()

				writeOut(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type": "content_block_delta",
						"delta": map[string]any{
							"type": "text_delta",
							"text": "SLOW_TURN_STARTED",
						},
					},
				})
				go func() {
					<-intCh
					// Simulate asynchronous delayed `"result"` frame arriving 60ms AFTER interrupt!
					time.Sleep(60 * time.Millisecond)
					writeOut(map[string]any{
						"type":     "result",
						"subtype":  "error_during_execution",
						"is_error": true,
						"result":   "interrupted slow turn",
					})
				}()
				continue
			}

			go func(txt string, img, res bool) {
				writeOut(map[string]any{
					"type": "assistant",
					"message": map[string]any{
						"content": []map[string]any{
							{
								"type": "tool_use",
								"id":   "toolu_mock_edit_1",
								"name": "Edit",
								"input": map[string]any{
									"file_path":  "hello.go",
									"old_string": "v1",
									"new_string": "v2",
								},
							},
						},
					},
				})
				writeOut(map[string]any{
					"type": "user",
					"message": map[string]any{
						"content": []map[string]any{
							{
								"type":        "tool_result",
								"tool_use_id": "toolu_mock_edit_1",
								"content":     "Updated hello.go",
								"is_error":    false,
							},
						},
					},
				})
				reply := "Echo from mock Claude: " + txt
				if img {
					reply += " [HAS_IMAGE]"
				}
				if res {
					reply += " [HAS_RESOURCE]"
				}
				// Slight delay so if Turn 1's stale result leaked, it would prematurely resolve Turn 2 BEFORE this reply!
				time.Sleep(90 * time.Millisecond)
				writeOut(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type": "content_block_delta",
						"delta": map[string]any{
							"type": "text_delta",
							"text": reply,
						},
					},
				})
				writeOut(map[string]any{
					"type":     "result",
					"subtype":  "success",
					"is_error": false,
					"result":   reply,
				})
			}(promptTxt, hasImage, hasResource)
		}
	}
}

func TestClaudeStreamJSONBridge_LivePulledModelsCancelFenceControlErrorsAndMultimodal(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VTL_CLAUDE_PREFIX_ARGS", `["--mock-claude-cli"]`)
	t.Setenv("MOCK_ASSERT_NO_BASE_URL", "1")
	t.Setenv("ANTHROPIC_BASE_URL", "")

	c2bR, c2bW := io.Pipe()
	b2cR, b2cW := io.Pipe()

	b := bridge.New(c2bR, b2cW, bridge.Options{
		ClaudeExecutablePath: selfExe,
		OfficialTrack:        true,
		GatewayBaseURL:       "http://127.0.0.1:9999/should-be-ignored-in-official-track",
		StripNativeTools:     true,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	defer b.Close()

	go func() { _ = b.ServeACP(ctx) }()

	clientPeer := acp.NewPeer(b2cR, c2bW)
	var mu sync.Mutex
	var updates []acp.NormalizedUpdate
	slowStarted := make(chan struct{}, 1)
	clientPeer.OnNotify(acp.MethodSessionUpdate, func(_ context.Context, raw json.RawMessage) {
		if u, pErr := acp.ParseSessionUpdate(raw); pErr == nil {
			mu.Lock()
			updates = append(updates, u)
			mu.Unlock()
			if u.UpdateKind == "agent_message_chunk" && u.Content != nil && strings.Contains(u.Content.Text, "SLOW_TURN_STARTED") {
				select {
				case slowStarted <- struct{}{}:
				default:
				}
			}
		}
	})
	go func() { _ = clientPeer.Serve(ctx) }()

	var initRes acp.InitializeResult
	if err := clientPeer.Call(ctx, acp.MethodInitialize, acp.InitializeParams{
		ProtocolVersion: acp.V1ProtocolVersion(),
	}, &initRes); err != nil {
		t.Fatalf("ACP initialize: %v", err)
	}

	var newRes acp.SessionNewResult
	if err := clientPeer.Call(ctx, acp.MethodSessionNew, acp.SessionNewParams{
		Cwd: t.TempDir(),
	}, &newRes); err != nil {
		t.Fatalf("ACP session/new: %v", err)
	}

	discovered := acp.ExtractDiscoveredModels(newRes)
	if len(discovered) != 2 || discovered[0].ID != "claude-sonnet-live-pulled" || !discovered[0].IsDefault {
		t.Fatalf("expected 2 live agent-pulled models from Claude CLI initialize response, got %+v", discovered)
	}
	// L87: the levels Claude Code reported per model; no default (it does not say); no supportsEffort = no levels.
	if s := discovered[0]; !s.EffortsReported || !slices.Equal(s.Efforts, []string{"low", "medium", "high", "xhigh", "max"}) || s.DefaultEffort != "" {
		t.Fatalf("sonnet levels: %+v", s)
	}
	if o := discovered[1]; !o.EffortsReported || len(o.Efforts) != 0 {
		t.Fatalf("a model without supportsEffort has no levels: %+v", o)
	}

	// 1. Verify control_response error from `set_model` is propagated back as an ACP error instead of swallowed!
	if err := clientPeer.Call(ctx, acp.MethodSessionSetConfig, acp.SessionSetConfigOptionParams{
		SessionID: newRes.SessionID,
		ConfigID:  "model",
		Value:     "invalid-model-xyz",
	}, nil); err == nil {
		t.Fatal("expected set_model control_response error to be returned to caller")
	}

	// 2. Start slow Turn 1, cancel via ACP Notification (`OnNotify`), and immediately run Turn 2 with image + resource blocks!
	turn1ErrCh := make(chan error, 1)
	var turn1Res acp.SessionPromptResult
	go func() {
		turn1ErrCh <- clientPeer.Call(ctx, acp.MethodSessionPrompt, acp.SessionPromptParams{
			SessionID: newRes.SessionID,
			Prompt:    []acp.ContentBlock{acp.TextBlock("SLOW_CANCEL_TARGET")},
		}, &turn1Res)
	}()

	<-slowStarted
	if err := clientPeer.Notify(acp.MethodSessionCancel, acp.SessionCancelParams{SessionID: newRes.SessionID}); err != nil {
		t.Fatalf("Notify session/cancel: %v", err)
	}
	if err := <-turn1ErrCh; err != nil {
		t.Fatalf("Turn 1 after cancel returned error: %v", err)
	}
	if turn1Res.StopReason != "cancelled" {
		t.Fatalf("expected Turn 1 stopReason=cancelled, got %q", turn1Res.StopReason)
	}

	// Immediately start Turn 2 while Turn 1's 60ms delayed error `result` frame is still in flight!
	var promptRes acp.SessionPromptResult
	if err := clientPeer.Call(ctx, acp.MethodSessionPrompt, acp.SessionPromptParams{
		SessionID: newRes.SessionID,
		Prompt: []acp.ContentBlock{
			acp.TextBlock("verify dual-track"),
			{Type: "image", MimeType: "image/png", Data: "iVBORw0KGgo="},
			{Type: "resource", Resource: json.RawMessage(`{"uri":"file:///a.txt","mimeType":"text/plain","text":"hello resource"}`)},
		},
	}, &promptRes); err != nil {
		t.Fatalf("Turn 2 session/prompt failed (likely hit stale Turn 1 result!): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	var sawTool, sawMultimodalEcho bool
	for _, u := range updates {
		if (u.UpdateKind == "tool_call" || u.UpdateKind == "tool_call_update") && u.ToolCallID == "toolu_mock_edit_1" {
			sawTool = true
		}
		if u.UpdateKind == "agent_message_chunk" && u.Content != nil &&
			strings.Contains(u.Content.Text, "verify dual-track") &&
			strings.Contains(u.Content.Text, "[HAS_IMAGE]") &&
			strings.Contains(u.Content.Text, "[HAS_RESOURCE]") {
			sawMultimodalEcho = true
		}
	}
	if !sawTool || !sawMultimodalEcho {
		t.Fatalf("expected Turn 2 full completion with image & resource blocks, sawTool=%v sawMultimodalEcho=%v updates=%+v", sawTool, sawMultimodalEcho, updates)
	}
}

func TestClaudeModeBWrapperFlagsAndNoFakeDirectRelayKey(t *testing.T) {
	ctx := context.Background()
	fakeWrapper := filepath.Join(t.TempDir(), "claude-agent-acp.exe")
	if err := os.WriteFile(fakeWrapper, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := adapterkit.NewHandler(claudeCodeAdapterSpec())
	res, err := h.PrepareLaunch(ctx, connect.NewRequest(&acphostv1.PrepareLaunchRequest{
		TrackMode:      acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT,
		RuntimeDataDir: filepath.Join(t.TempDir(), "rt"),
		DirectBaseUrl:  "https://relay.example.com",
		DirectApiKey:   "",
		ModelId:        "claude-sonnet-4-5",
		Effort:         "high",
		UserOverride: &acphostv1.RuntimeOverrideConfig{
			ExecutablePath: fakeWrapper,
		},
	}))
	if err != nil {
		t.Fatalf("PrepareLaunch Mode B: %v", err)
	}
	plan := res.Msg.GetPlan()
	for _, kv := range plan.GetEnv() {
		if strings.Contains(kv, "direct-relay") {
			t.Fatalf("Mode B must NOT inject fake 'direct-relay' token: %q", kv)
		}
	}
	args := plan.GetArgs()
	if !slices.Contains(args, "--model") || !slices.Contains(args, "--effort") {
		t.Fatalf("expected Mode B to pass --model and --effort flags, got %v", args)
	}
}

// E4: direct mode mounts the Vantaloom MCP (cross-agent tools only) and both direct and gateway reload it in place;
// official subscription mounts nothing.
func TestClaudeBridgeMountsCrossAgentToolsByTrack(t *testing.T) {
	ctx := context.Background()
	fakeClaude := filepath.Join(t.TempDir(), "claude.exe")
	if err := os.WriteFile(fakeClaude, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := adapterkit.NewHandler(claudeCodeAdapterSpec())
	launch := func(track acphostv1.AgentTrackMode) *acphostv1.AcpLaunchPlan {
		t.Helper()
		res, err := h.PrepareLaunch(ctx, connect.NewRequest(&acphostv1.PrepareLaunchRequest{
			TrackMode:       track,
			RuntimeDataDir:  t.TempDir(),
			DirectBaseUrl:   "https://relay.example.com",
			GatewayBaseUrl:  "http://127.0.0.1:1/v3/llm-proxy",
			HttpMcpEndpoint: &acphostv1.AcpMcpEndpoint{Name: "vantaloom", TransportType: "http", Url: "http://127.0.0.1:2/mcp/x"},
			UserOverride:    &acphostv1.RuntimeOverrideConfig{ExecutablePath: fakeClaude},
		}))
		if err != nil {
			t.Fatalf("PrepareLaunch %v: %v", track, err)
		}
		return res.Msg.GetPlan()
	}
	hasMCPConfig := func(p *acphostv1.AcpLaunchPlan) bool {
		return slices.ContainsFunc(p.GetEnv(), func(kv string) bool { return strings.HasPrefix(kv, "VTL_CLAUDE_MCP_CONFIG=") })
	}
	direct := launch(acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT)
	if !hasMCPConfig(direct) || !direct.GetCrossAgentToolsOnly() || !direct.GetReloadToolsInPlace() {
		t.Fatalf("direct: mcp=%v crossAgentOnly=%v reload=%v", hasMCPConfig(direct), direct.GetCrossAgentToolsOnly(), direct.GetReloadToolsInPlace())
	}
	gw := launch(acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY)
	if !hasMCPConfig(gw) || gw.GetCrossAgentToolsOnly() || !gw.GetReloadToolsInPlace() {
		t.Fatalf("gateway: mcp=%v crossAgentOnly=%v reload=%v", hasMCPConfig(gw), gw.GetCrossAgentToolsOnly(), gw.GetReloadToolsInPlace())
	}
	// G6: official subscription mounts Vantaloom's MCP the way a user adds one (the host scopes what it lists).
	official := launch(acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION)
	if !hasMCPConfig(official) || official.GetCrossAgentToolsOnly() {
		t.Fatal("official subscription mounts Vantaloom's MCP through --mcp-config")
	}
}

func TestClaudeTranscriptImportAndExportRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	rounds := []*acphostv1.CanonicalRound{
		{
			RoundId:         "r-1",
			StartedAtUnixMs: 1700000000000,
			SourceRuntimeId: "vantaloom",
			Items: []*acphostv1.CanonicalTurnItem{
				{Kind: "user", Text: "Check main.go"},
				{Kind: "thought", Text: "Reading main.go first"},
				{Kind: "tool", CallId: "tc-1", ToolName: "Read", AcpKind: "read", ArgumentsJson: `{"file_path":"main.go"}`, OutputText: "package main"},
				{Kind: "assistant", Text: "main.go defines package main."},
			},
		},
	}
	dest := filepath.Join(tmp, "exported.jsonl")
	outPath, written, err := transcript.ExportClaudeTranscript(dest, "sess-rt-1", "Check main.go", tmp, rounds)
	if err != nil || written == 0 || outPath == "" {
		t.Fatalf("ExportClaudeTranscript failed: path=%q written=%d err=%v", outPath, written, err)
	}

	title, cwd, importedRounds, err := transcript.ImportClaudeTranscript(dest)
	if err != nil {
		t.Fatalf("ImportClaudeTranscript failed: %v", err)
	}
	if len(importedRounds) != 1 || title != "Check main.go" || cwd != tmp {
		t.Fatalf("unexpected imported transcript: rounds=%d title=%q cwd=%q", len(importedRounds), title, cwd)
	}
	if len(importedRounds[0].GetItems()) < 3 {
		t.Fatalf("expected user + tool + assistant items in imported round, got %+v", importedRounds[0].GetItems())
	}
}
