package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"connectrpc.com/connect"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// H11 (web_search_mount.go): Claude Code keeps its own WebSearch / WebFetch — on the gateway the plugin's two tools
// are left off the mount; on a direct endpoint that is not Anthropic's API WebSearch is switched off and the plugin's
// search mounted instead; on Anthropic's own API, and in the official subscription, nothing changes.
func TestClaudeWebToolsPerConnectionMode(t *testing.T) {
	bins := t.TempDir()
	h := adapterkit.NewHandler(claudeCodeAdapterSpec())
	for _, name := range []string{"claude.exe", "claude-agent-acp.exe"} {
		exe := filepath.Join(bins, name)
		if err := os.WriteFile(exe, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
		launch := func(track acphostv1.AgentTrackMode, directURL string) *acphostv1.AcpLaunchPlan {
			t.Helper()
			res, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
				TrackMode: track, RuntimeDataDir: t.TempDir(), DirectBaseUrl: directURL,
				GatewayBaseUrl: "http://127.0.0.1:1/v3/llm-proxy",
				UserOverride:   &acphostv1.RuntimeOverrideConfig{ExecutablePath: exe},
			}))
			if err != nil {
				t.Fatalf("%s %v: %v", name, track, err)
			}
			return res.Msg.GetPlan()
		}
		searchOff := func(p *acphostv1.AcpLaunchPlan) bool {
			if slices.Contains(p.GetEnv(), "VTL_CLAUDE_NATIVE_SEARCH_OFF=1") {
				return true
			}
			var meta struct {
				ClaudeCode struct {
					Options struct {
						DisallowedTools []string `json:"disallowedTools"`
					} `json:"options"`
				} `json:"claudeCode"`
			}
			_ = json.Unmarshal([]byte(p.GetSessionNewMetaJson()), &meta)
			return slices.Contains(meta.ClaudeCode.Options.DisallowedTools, "WebSearch")
		}

		gw := launch(acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY, "")
		if !slices.Contains(gw.GetMountOmitTools(), "vantaloom_web_search") || !slices.Contains(gw.GetMountOmitTools(), "vantaloom_web_read") || searchOff(gw) {
			t.Fatalf("%s gateway: omit=%v", name, gw.GetMountOmitTools())
		}
		third := launch(acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT, "https://relay.example.com")
		if !slices.Equal(third.GetMountExtraTools(), []string{"vantaloom_web_search"}) || !searchOff(third) {
			t.Fatalf("%s third-party direct: extra=%v searchOff=%v", name, third.GetMountExtraTools(), searchOff(third))
		}
		own := launch(acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT, "https://api.anthropic.com")
		if len(own.GetMountExtraTools()) != 0 || searchOff(own) {
			t.Fatalf("%s Anthropic direct: extra=%v searchOff=%v", name, own.GetMountExtraTools(), searchOff(own))
		}
	}
}
