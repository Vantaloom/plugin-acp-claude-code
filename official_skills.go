package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// Official subscription (G6): the conversation's Vantaloom skills reach Claude Code the way a user adds skills to it —
// a plugin loaded for this session only (`claude --plugin-dir <dir>`), its skills/ holding the skill folders. They
// show up and are invoked like any plugin's skills (/vantaloom:<name>); the prompt is not touched and ~/.claude is not
// written. The plugin directory lives in the runtime data dir and goes with the session.

const claudeSkillsPluginName = "vantaloom"

// materializeClaudeSkillsPlugin writes the plugin for the request's skill folders (none: nothing to load).
func materializeClaudeSkillsPlugin(req *acphostv1.PrepareLaunchRequest, draft *adapterkit.LaunchDraft) error {
	folders := req.GetSkillFolders()
	if len(folders) == 0 {
		return nil
	}
	rtDir := strings.TrimSpace(req.GetRuntimeDataDir())
	if rtDir == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("runtime_data_dir is required to load Vantaloom's skills into claude"))
	}
	root := filepath.Join(rtDir, fmt.Sprintf("claude-skills-%d", time.Now().UnixNano()))
	pluginDir := filepath.Join(root, claudeSkillsPluginName)
	manifest, _ := json.MarshalIndent(map[string]any{
		"name":        claudeSkillsPluginName,
		"description": "Skills from Vantaloom",
		"version":     "1.0.0",
	}, "", "  ")
	if err := adapterkit.WritePrivateFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), manifest); err != nil {
		return fmt.Errorf("write claude skills plugin manifest: %w", err)
	}
	if err := adapterkit.CopySkillFolders(folders, filepath.Join(pluginDir, "skills")); err != nil {
		return err
	}
	draft.Env = append(draft.Env, "VTL_CLAUDE_PLUGIN_DIR="+pluginDir)
	draft.EphemeralCleanupPaths = append(draft.EphemeralCleanupPaths, root)
	return nil
}

// materializeClaudeSkillOverrides writes a session-only `--settings <file>` with `skillOverrides: {<name>: "off"}` for
// every user-level skill in ~/.claude/skills when context sync is enabled (H12). Claude Code's flag-settings layer
// disables the bare user skills while leaving `--plugin-dir` (`vantaloom:<name>`) plugin skills untouched.
func materializeClaudeSkillOverrides(req *acphostv1.PrepareLaunchRequest, draft *adapterkit.LaunchDraft) error {
	if req.GetContextSyncDisabled() {
		return nil
	}
	cfgDir, err := claudeConfigDir()
	if err != nil {
		return err
	}
	userSkills := adapterkit.ScanSkills(filepath.Join(cfgDir, "skills"), "user", adapterkit.OfficialTrackOnly)
	if len(userSkills) == 0 {
		return nil
	}
	rtDir := strings.TrimSpace(req.GetRuntimeDataDir())
	if rtDir == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("runtime_data_dir is required to write claude skillOverrides settings"))
	}
	overrides := make(map[string]string, len(userSkills))
	for _, sk := range userSkills {
		if name := strings.TrimSpace(sk.GetName()); name != "" {
			overrides[name] = "off"
		}
		if dirBase := filepath.Base(filepath.Dir(sk.GetPath())); dirBase != "" && dirBase != "." {
			overrides[dirBase] = "off"
		}
	}
	raw, err := json.Marshal(map[string]any{"skillOverrides": overrides})
	if err != nil {
		return fmt.Errorf("marshal claude skillOverrides: %w", err)
	}
	settingsFile := filepath.Join(rtDir, fmt.Sprintf("claude-settings-%d.json", time.Now().UnixNano()))
	if err := adapterkit.WritePrivateFile(settingsFile, raw); err != nil {
		return fmt.Errorf("write claude settings %q: %w", settingsFile, err)
	}
	draft.Env = append(draft.Env, "VTL_CLAUDE_SETTINGS_FILE="+settingsFile)
	draft.EphemeralCleanupPaths = append(draft.EphemeralCleanupPaths, settingsFile)
	return nil
}
