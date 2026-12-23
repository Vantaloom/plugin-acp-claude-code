package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// The Vantaloom MCP server is attached on the direct endpoint too (acp-host lists only the supplementary tools there,
// e.g. cross-session orchestration); the official subscription gets none (L18 §3.2).
func TestClaudeMCPServerPerTrack(t *testing.T) {
	ctx := context.Background()
	fakeCLI := filepath.Join(t.TempDir(), "claude.exe")
	if err := os.WriteFile(fakeCLI, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := adapterkit.NewHandler(claudeCodeAdapterSpec())
	endpoint := &acphostv1.AcpMcpEndpoint{
		Url:     "http://127.0.0.1:1/mcp/vantaloom:conv-1:abc",
		Headers: []*acphostv1.AcpMcpHeader{{Name: "Authorization", Value: "Bearer t"}},
	}
	strip := false
	prepare := func(track acphostv1.AgentTrackMode, exe string) *acphostv1.AcpLaunchPlan {
		t.Helper()
		res, err := h.PrepareLaunch(ctx, connect.NewRequest(&acphostv1.PrepareLaunchRequest{
			TrackMode:        track,
			RuntimeDataDir:   filepath.Join(t.TempDir(), "rt"),
			DirectBaseUrl:    "https://relay.example.com",
			HttpMcpEndpoint:  endpoint,
			StripNativeTools: strip,
			UserOverride:     &acphostv1.RuntimeOverrideConfig{ExecutablePath: exe},
		}))
		if err != nil {
			t.Fatalf("PrepareLaunch %v: %v", track, err)
		}
		return res.Msg.GetPlan()
	}
	mcpConfigOf := func(plan *acphostv1.AcpLaunchPlan) string {
		for _, kv := range plan.GetEnv() {
			if v, ok := strings.CutPrefix(kv, "VTL_CLAUDE_MCP_CONFIG="); ok {
				return v
			}
		}
		return ""
	}

	direct := prepare(acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT, fakeCLI)
	cfg := mcpConfigOf(direct)
	if cfg == "" {
		t.Fatalf("direct endpoint: expected a Vantaloom MCP config, env=%v", direct.GetEnv())
	}
	raw, err := os.ReadFile(cfg)
	if err != nil || !strings.Contains(string(raw), endpoint.GetUrl()) || !strings.Contains(string(raw), `"vantaloom"`) {
		t.Fatalf("direct endpoint MCP config = %s (%v)", raw, err)
	}

	// G6: official subscription gets it too, the way a user adds an MCP server (--mcp-config).
	if official := prepare(acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION, fakeCLI); mcpConfigOf(official) == "" {
		t.Fatalf("official subscription gets the Vantaloom MCP server, env=%v", official.GetEnv())
	}

	// On the gateway without Claude's own tools, Vantaloom's are loaded up front; otherwise the CLI decides.
	for _, strip = range []bool{false, true} {
		raw, err := os.ReadFile(mcpConfigOf(prepare(acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY, fakeCLI)))
		if err != nil || strings.Contains(string(raw), `"alwaysLoad":true`) != strip {
			t.Fatalf("own tools off %v: MCP config %s (%v)", strip, raw, err)
		}
	}
	strip = false

	wrapper := filepath.Join(t.TempDir(), "claude-agent-acp.exe")
	if err := os.WriteFile(wrapper, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if plan := prepare(acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT, wrapper); plan.GetOmitMcpInSessionNew() {
		t.Fatal("ACP wrapper on the direct endpoint must receive the Vantaloom MCP server in session/new")
	}
}
