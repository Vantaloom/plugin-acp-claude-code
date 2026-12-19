package main

// The user-level skills, instruction / memory files and MCP servers Claude Code reads, for the 技能 / 记忆 / MCP
// pages. Only the official subscription runs `claude` on the user's own config directory; the gateway and direct
// endpoint run it on a private CLAUDE_CONFIG_DIR per conversation (config_isolation.go), so these apply to the
// official subscription only. Project-level sources (the workspace's CLAUDE.md,
// .claude/skills, .mcp.json) depend on the session's folder: the 会话设置 pages show what a session actually loaded,
// as Claude Code itself reports it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// claudeConfigDir is where the CLI keeps its user config: $CLAUDE_CONFIG_DIR (inherited by the child) or ~/.claude.
func claudeConfigDir() (string, error) {
	if d := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); d != "" {
		return d, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".claude"), nil
}

// claudeStateFile is the CLI's .claude.json (user-scope MCP servers live there): inside $CLAUDE_CONFIG_DIR when set,
// next to ~/.claude otherwise.
func claudeStateFile(configDir string) string {
	if strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")) != "" {
		return filepath.Join(configDir, ".claude.json")
	}
	return filepath.Join(filepath.Dir(configDir), ".claude.json")
}

func claudeContextSources(_ context.Context) ([]*acphostv1.AgentContextSource, error) {
	cfg, err := claudeConfigDir()
	if err != nil {
		return nil, err
	}
	official := adapterkit.OfficialTrackOnly
	var out []*acphostv1.AgentContextSource
	// Primary user-level rule file (~/.claude/CLAUDE.md): always declared writable (even if not created yet) and copied
	// read-only into isolated gateway/direct config directories so Claude reads it natively across all tracks (H12).
	out = adapterkit.AppendSource(out, adapterkit.RuleFileSource(filepath.Join(cfg, "CLAUDE.md"), "user", adapterkit.AllTrackModes))
	for _, rf := range adapterkit.ScanMarkdownFiles(adapterkit.SourceInstructions, filepath.Join(cfg, "rules"), "user", adapterkit.AllTrackModes) {
		rf.Writable = true
		out = append(out, rf)
	}
	out = append(out, claudeAutoMemories(cfg)...)
	out = append(out, adapterkit.ScanSkills(filepath.Join(cfg, "skills"), "user", official)...)
	stateFile := claudeStateFile(cfg)
	servers, err := claudeUserMcpServers(stateFile)
	if err != nil {
		// Fault isolation (P0-01): surface broken .claude.json as a diagnostic item without dropping healthy CLAUDE.md/skills.
		out = append(out, &acphostv1.AgentContextSource{
			Kind:   adapterkit.SourceMCP,
			Name:   filepath.Base(stateFile),
			Path:   stateFile,
			Scope:  "user",
			Detail: err.Error(),
			Status: "error",
			Modes:  slices.Clone(official),
			Exists: true,
		})
		return out, nil
	}
	return append(out, servers...), nil
}

// claudeAutoMemories lists each project's auto-memory index (<config>/projects/<project>/memory/MEMORY.md), the file
// Claude Code loads into a session started in that project.
func claudeAutoMemories(cfg string) []*acphostv1.AgentContextSource {
	entries, err := os.ReadDir(filepath.Join(cfg, "projects"))
	if err != nil {
		return nil
	}
	var out []*acphostv1.AgentContextSource
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		s := adapterkit.FileSource(adapterkit.SourceMemory, filepath.Join(cfg, "projects", e.Name(), "memory", "MEMORY.md"), "auto", adapterkit.OfficialTrackOnly)
		if s != nil {
			s.Name = e.Name()
			out = append(out, s)
		}
	}
	return out
}

// claudeSanitizeProjectPath mirrors Claude Code's sessionStoragePortable.ts `sanitizePath(name)`
// (`name.replace(/[^a-zA-Z0-9]/g, '-')`, capped at 200 chars).
func claudeSanitizeProjectPath(dir string) string {
	var b strings.Builder
	for _, r := range filepath.Clean(dir) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := b.String()
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// claudeProjectDirMatchesKeyForOS matches a `<claudeConfigDir>/projects/<folder>` name against a sanitized workspace key.
// Prefix matching (`<key>-<hash>`) is strictly restricted to `len(key) >= 200` (Claude Code's 200-character truncation
// threshold), preventing `/Users/alice/app` from ever matching `-Users-alice-app-backend` (P1-02).
func claudeProjectDirMatchesKeyForOS(goos, folderName, key string) bool {
	if folderName == "" || key == "" {
		return false
	}
	truncated := len(key) >= 200
	if strings.EqualFold(goos, "windows") {
		if strings.EqualFold(folderName, key) {
			return true
		}
		return truncated && strings.HasPrefix(strings.ToLower(folderName), strings.ToLower(key)+"-")
	}
	if folderName == key {
		return true
	}
	return truncated && strings.HasPrefix(folderName, key+"-")
}

// claudeWorkspaceAutoMemories finds `<claudeConfigDir>/projects/<sanitized-cwd>/memory` for each requested workspace
// root, returning scope="project-auto" sources for 会话设置 → 记忆 (H12).
func claudeWorkspaceAutoMemories(_ context.Context, workspaceRoots []string) ([]*acphostv1.AgentContextSource, error) {
	cfg, err := claudeConfigDir()
	if err != nil {
		return nil, nil
	}
	projectsDir := filepath.Join(cfg, "projects")
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return nil, nil
	}
	var out []*acphostv1.AgentContextSource
	for _, root := range workspaceRoots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		key := claudeSanitizeProjectPath(root)
		if key == "" {
			continue
		}
		matchedFolder := ""
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			if claudeProjectDirMatchesKeyForOS(runtime.GOOS, name, key) {
				matchedFolder = name
				break
			}
		}
		if matchedFolder == "" {
			continue
		}
		memDir := filepath.Join(projectsDir, matchedFolder, "memory")
		if st, err := os.Stat(memDir); err == nil && st.IsDir() {
			out = append(out, &acphostv1.AgentContextSource{
				Kind:   adapterkit.SourceMemory,
				Name:   root,
				Path:   memDir,
				Scope:  "project-auto",
				Modes:  slices.Clone(adapterkit.OfficialTrackOnly),
				Exists: true,
			})
		}
	}
	return out, nil
}

// claudeUserMcpServers lists the user-scope servers in .claude.json (`mcpServers`): name, how it starts, and a
// secret-scrubbed structured declaration (only pure `${VAR}` references come along; literal values stay behind and
// their key names are recorded in secret_env_keys / secret_header_keys for refill in Vantaloom, H12).
func claudeUserMcpServers(stateFile string) ([]*acphostv1.AgentContextSource, error) {
	raw, err := os.ReadFile(stateFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", stateFile, err)
	}
	var state struct {
		McpServers map[string]mcpServerDecl `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, fmt.Errorf("parse %s: %w", stateFile, err)
	}
	names := make([]string, 0, len(state.McpServers))
	for n := range state.McpServers {
		names = append(names, n)
	}
	slices.Sort(names)
	out := make([]*acphostv1.AgentContextSource, 0, len(names))
	for _, n := range names {
		d := state.McpServers[n]
		decl := d.toStructured()
		if decl == nil {
			continue
		}
		src := &acphostv1.AgentContextSource{
			Kind: adapterkit.SourceMCP, Name: n, Path: stateFile, Scope: "user",
			Detail: d.launch(), Modes: slices.Clone(adapterkit.OfficialTrackOnly), Exists: true,
			Mcp: decl,
		}
		if decl.GetDisabledInSource() {
			src.Status = "disabled"
		}
		out = append(out, src)
	}
	return out, nil
}

type mcpServerDecl struct {
	Type      string            `json:"type"`
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env"`
	URL       string            `json:"url"`
	ServerURL string            `json:"serverUrl"`
	HTTPURL   string            `json:"httpUrl"`
	Headers   map[string]string `json:"headers"`
	Disabled  bool              `json:"disabled"`
	Enabled   *bool             `json:"enabled"`
}

func (d mcpServerDecl) address() string {
	return adapterkit.FirstNonEmpty(d.URL, d.ServerURL, d.HTTPURL)
}

func (d mcpServerDecl) isDisabled() bool {
	return d.Disabled || (d.Enabled != nil && !*d.Enabled)
}

func (d mcpServerDecl) toStructured() *acphostv1.AgentContextMcpDecl {
	if cmd := strings.TrimSpace(d.Command); cmd != "" {
		safeEnv, secretKeys := adapterkit.ScrubMCPVariables(d.Env)
		return &acphostv1.AgentContextMcpDecl{
			Transport:        "stdio",
			Command:          cmd,
			Args:             slices.Clone(d.Args),
			SafeEnv:          safeEnv,
			SecretEnvKeys:    secretKeys,
			DisabledInSource: d.isDisabled(),
		}
	}
	addr := strings.TrimSpace(d.address())
	if addr == "" {
		return nil
	}
	transport := "http"
	if strings.EqualFold(strings.TrimSpace(d.Type), "sse") {
		transport = "unsupported_sse"
	}
	safeHdrs, secretHdrs := adapterkit.ScrubMCPVariables(d.Headers)
	return &acphostv1.AgentContextMcpDecl{
		Transport:        transport,
		Url:              addr,
		SafeHeaders:      safeHdrs,
		SecretHeaderKeys: secretHdrs,
		DisabledInSource: d.isDisabled(),
	}
}

func (d mcpServerDecl) launch() string {
	if addr := d.address(); addr != "" {
		return adapterkit.MCPAddressForDisplay(addr)
	}
	return strings.TrimSpace(d.Command)
}
