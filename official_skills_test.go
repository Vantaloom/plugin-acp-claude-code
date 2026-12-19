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

// G6: official subscription — Vantaloom's MCP server through --mcp-config and the conversation's skills as a session
// plugin (--plugin-dir with .claude-plugin/plugin.json and skills/<name>/SKILL.md). Measured with Claude Code 2.1.278:
// such a skill is listed to the model as "vantaloom:<name>" like any plugin skill.
func TestClaudeOfficialMountsMCPAndSkills(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude.exe")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(t.TempDir(), "vtl-demo")
	if err := os.MkdirAll(filepath.Join(skill, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: vtl-demo\ndescription: d\n---\n"), 0o600)
	_ = os.WriteFile(filepath.Join(skill, "scripts", "run.ps1"), []byte("echo hi"), 0o600)
	h := adapterkit.NewHandler(claudeCodeAdapterSpec())
	res, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
		TrackMode: acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION, RuntimeDataDir: t.TempDir(),
		UserOverride:    &acphostv1.RuntimeOverrideConfig{ExecutablePath: bin},
		HttpMcpEndpoint: &acphostv1.AcpMcpEndpoint{Url: "http://127.0.0.1:41990/mcp/s1"},
		SkillFolders:    []*acphostv1.SkillFolder{{Name: "vtl-demo", Dir: skill}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, kv := range res.Msg.GetPlan().GetEnv() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	if env["VTL_CLAUDE_OFFICIAL_TRACK"] != "1" || env["VTL_CLAUDE_MCP_CONFIG"] == "" {
		t.Fatalf("official track with an MCP config: %v", env)
	}
	plugin := env["VTL_CLAUDE_PLUGIN_DIR"]
	for _, f := range []string{".claude-plugin/plugin.json", "skills/vtl-demo/SKILL.md", "skills/vtl-demo/scripts/run.ps1"} {
		if _, err := os.Stat(filepath.Join(plugin, filepath.FromSlash(f))); err != nil {
			t.Fatalf("plugin dir is missing %s: %v", f, err)
		}
	}
	if filepath.Base(plugin) != "vantaloom" {
		t.Fatalf("the plugin is named vantaloom: %s", plugin)
	}
}

func TestClaudeSyncStripsUserSkillsAndMcpUntilSyncDisabled(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	if err := os.MkdirAll(filepath.Join(cfg, "skills", "user-lint"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(cfg, "skills", "user-lint", "SKILL.md"), []byte("---\nname: user-lint\ndescription: lint\n---\n"), 0o600)
	bin := filepath.Join(t.TempDir(), "claude.exe")
	_ = os.WriteFile(bin, []byte("stub"), 0o755)
	h := adapterkit.NewHandler(claudeCodeAdapterSpec())

	// Sync ON (default): VTL_CLAUDE_STRICT_MCP=1 and VTL_CLAUDE_SETTINGS_FILE carries skillOverrides.
	resOn, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
		TrackMode:       acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION,
		RuntimeDataDir:  t.TempDir(),
		UserOverride:    &acphostv1.RuntimeOverrideConfig{ExecutablePath: bin},
		HttpMcpEndpoint: &acphostv1.AcpMcpEndpoint{Url: "http://127.0.0.1:41990/mcp/s1"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	envOn := map[string]string{}
	for _, kv := range resOn.Msg.GetPlan().GetEnv() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envOn[k] = v
		}
	}
	if envOn["VTL_CLAUDE_STRICT_MCP"] != "1" || envOn["VTL_CLAUDE_SETTINGS_FILE"] == "" {
		t.Fatalf("expected strict MCP and skillOverrides settings file when sync is on: %v", envOn)
	}
	rawSettings, err := os.ReadFile(envOn["VTL_CLAUDE_SETTINGS_FILE"])
	if err != nil || !strings.Contains(string(rawSettings), `"user-lint":"off"`) {
		t.Fatalf("settings file = %q, %v", rawSettings, err)
	}

	// Sync OFF: neither VTL_CLAUDE_STRICT_MCP nor VTL_CLAUDE_SETTINGS_FILE is set.
	resOff, err := h.PrepareLaunch(context.Background(), connect.NewRequest(&acphostv1.PrepareLaunchRequest{
		TrackMode:           acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION,
		RuntimeDataDir:      t.TempDir(),
		ContextSyncDisabled: true,
		UserOverride:        &acphostv1.RuntimeOverrideConfig{ExecutablePath: bin},
		HttpMcpEndpoint:     &acphostv1.AcpMcpEndpoint{Url: "http://127.0.0.1:41990/mcp/s1"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range resOff.Msg.GetPlan().GetEnv() {
		if strings.HasPrefix(kv, "VTL_CLAUDE_STRICT_MCP=") || strings.HasPrefix(kv, "VTL_CLAUDE_SETTINGS_FILE=") {
			t.Fatalf("sync off must not set stripping env, got %s", kv)
		}
	}
}
