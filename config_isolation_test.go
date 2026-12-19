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

// Gateway and direct endpoint (built-in bridge and external wrapper alike) run the CLI on a private config directory
// inside the conversation's runtime directory; the official subscription keeps the user's own; no runtime directory
// is an error, never a fall back to ~/.claude.
func TestClaudeConfigDirIsIsolatedOutsideTheOfficialSubscription(t *testing.T) {
	ctx := context.Background()
	bins := t.TempDir()
	h := adapterkit.NewHandler(claudeCodeAdapterSpec())
	launch := func(track acphostv1.AgentTrackMode, exe, rtDir string) (*acphostv1.AcpLaunchPlan, error) {
		res, err := h.PrepareLaunch(ctx, connect.NewRequest(&acphostv1.PrepareLaunchRequest{
			TrackMode:      track,
			RuntimeDataDir: rtDir,
			DirectBaseUrl:  "https://relay.example.com",
			GatewayBaseUrl: "http://127.0.0.1:1/v3/llm-proxy",
			UserOverride:   &acphostv1.RuntimeOverrideConfig{ExecutablePath: exe},
		}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetPlan(), nil
	}
	configDirOf := func(p *acphostv1.AcpLaunchPlan) string {
		for _, kv := range p.GetEnv() {
			if v, ok := strings.CutPrefix(kv, "CLAUDE_CONFIG_DIR="); ok {
				return v
			}
		}
		return ""
	}
	for _, name := range []string{"claude.exe", "claude-agent-acp.exe"} {
		exe := filepath.Join(bins, name)
		if err := os.WriteFile(exe, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, track := range []acphostv1.AgentTrackMode{
			acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY,
			acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT,
		} {
			rtDir := t.TempDir()
			plan, err := launch(track, exe, rtDir)
			if err != nil {
				t.Fatalf("%s %v: %v", name, track, err)
			}
			want := filepath.Join(rtDir, "claude-config")
			if got := configDirOf(plan); got != want {
				t.Fatalf("%s %v: CLAUDE_CONFIG_DIR = %q, want %q", name, track, got, want)
			}
			if st, err := os.Stat(want); err != nil || !st.IsDir() {
				t.Fatalf("%s %v: config dir not created: %v", name, track, err)
			}
			if _, err := launch(track, exe, ""); err == nil {
				t.Fatalf("%s %v: no runtime directory must fail the launch", name, track)
			}
		}
		official, err := launch(acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION, exe, t.TempDir())
		if err != nil {
			t.Fatalf("%s official: %v", name, err)
		}
		if got := configDirOf(official); got != "" {
			t.Fatalf("%s official subscription must keep the user's own config, got CLAUDE_CONFIG_DIR=%q", name, got)
		}
	}
}

// User instruction files (CLAUDE.md, rules/*.md) are copied read-only into isolated gateway/direct config dirs so
// user rules work across every track (AllTrackModes, H12); user skills and .claude.json MCP servers remain
// OfficialTrackOnly natively and are scrubbed when scanned.
func TestClaudeUserContextSourcesAndRulePassThrough(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	if err := os.WriteFile(filepath.Join(cfg, "CLAUDE.md"), []byte("# user rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg, "skills", "s1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "skills", "s1", "SKILL.md"), []byte("---\nname: s1\ndescription: d\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, ".claude.json"), []byte(`{"mcpServers":{"gh":{"command":"npx","args":["-y","gh"],"env":{"GITHUB_TOKEN":"${GITHUB_TOKEN}","RAW_KEY":"sk-123"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srcs, err := claudeContextSources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(srcs) != 3 {
		t.Fatalf("sources = %v", srcs)
	}
	for _, s := range srcs {
		switch s.GetKind() {
		case adapterkit.SourceInstructions:
			if !s.GetWritable() || !s.GetExists() || len(s.GetModes()) != 3 {
				t.Fatalf("instructions source = %+v", s)
			}
		case adapterkit.SourceSkill:
			if m := s.GetModes(); len(m) != 1 || m[0] != acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION {
				t.Fatalf("skill modes = %v", m)
			}
		case adapterkit.SourceMCP:
			if s.GetMcp() == nil || s.GetMcp().GetSafeEnv()["GITHUB_TOKEN"] != "${GITHUB_TOKEN}" || len(s.GetMcp().GetSecretEnvKeys()) != 1 || s.GetMcp().GetSecretEnvKeys()[0] != "RAW_KEY" {
				t.Fatalf("mcp decl = %+v", s.GetMcp())
			}
		}
	}

	// Verify isolatedClaudeConfigDir copies CLAUDE.md read-only without copying skills or .claude.json when sync is on.
	rtDir := t.TempDir()
	isoDir, err := isolatedClaudeConfigDir(&acphostv1.PrepareLaunchRequest{RuntimeDataDir: rtDir})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(isoDir, "CLAUDE.md")); err != nil || string(got) != "# user rule\n" {
		t.Fatalf("CLAUDE.md in isolated dir = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(isoDir, "skills")); !os.IsNotExist(err) {
		t.Fatalf("skills must not be copied into isolated dir when sync is enabled")
	}
	// When sync is disabled, skills are copied into isolated dir.
	isoSyncOff, err := isolatedClaudeConfigDir(&acphostv1.PrepareLaunchRequest{RuntimeDataDir: t.TempDir(), ContextSyncDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(isoSyncOff, "skills", "s1", "SKILL.md")); err != nil {
		t.Fatalf("skills must be copied when sync is disabled: %v", err)
	}
}
