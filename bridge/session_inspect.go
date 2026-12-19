package bridge

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// _vantaloom/session/inspect for Claude Code: its own system prompt is never shown (official prompt, untouched);
// what Vantaloom appended (--append-system-prompt) is. Tools are what the CLI announced in system/init (known after
// the first turn); Vantaloom's MCP tools (mcp__vantaloom__*) are reported under their host names so they can be
// switched off per conversation. Skills and memory come from the CLI's own get_context_usage report (memoryFiles:
// CLAUDE.md files and auto memory; skills.skillFrontmatter); whatever it does not report stays unknown.
func (b *Bridge) registerInspect() {
	b.acpPeer.Handle(acp.MethodVantaloomSessionInspect, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionInspectParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		s := b.getSession(p.SessionID)
		if s == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + p.SessionID}
		}
		s.mu.Lock()
		names := append([]string(nil), s.initTools...)
		initMcps := append([]acp.InspectMcpServer(nil), s.initMcpServers...)
		s.mu.Unlock()
		res := acp.SessionInspectResult{
			Prompt:     []acp.InspectPromptPart{{Label: "official", Visible: false}},
			McpServers: initMcps,
		}
		if strings.TrimSpace(s.sysAppend) != "" {
			res.Prompt = append(res.Prompt, acp.InspectPromptPart{Label: "append", Text: s.sysAppend, Visible: true})
		}
		for _, n := range names {
			if host, ok := strings.CutPrefix(n, "mcp__vantaloom__"); ok {
				res.Tools = append(res.Tools, acp.InspectTool{Name: host, Source: "mcp"})
				continue
			}
			res.Tools = append(res.Tools, acp.InspectTool{Name: n, Source: "native"})
		}
		if rawUsage, err := b.sendControlRequest(ctx, s, "inspect", map[string]any{"subtype": "get_context_usage"}, 5*time.Second); err == nil {
			res.Memory, res.Skills = ParseClaudeContextSources(rawUsage)
		}
		if rawMcp, err := b.sendControlRequest(ctx, s, "mcp_status", map[string]any{"subtype": "mcp_status"}, 3*time.Second); err == nil {
			if parsed := ParseClaudeMcpStatus(rawMcp); len(parsed) > 0 {
				res.McpServers = parsed
			}
		}
		return res, nil
	})
}

func normalizeClaudeMcpStatus(st string) string {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "connected", "running", "ready":
		return "connected"
	case "pending", "connecting":
		return "pending"
	case "needs-auth", "needs_auth", "unauthorized":
		return "needs-auth"
	case "disabled":
		return "disabled"
	case "":
		return "idle"
	default:
		return "failed"
	}
}

// ParseClaudeMcpStatus reads a `control_request {subtype: "mcp_status"}` reply (`{mcpServers: [...]}` or `[...]`).
func ParseClaudeMcpStatus(raw json.RawMessage) []acp.InspectMcpServer {
	type entry struct {
		Name   string            `json:"name"`
		Status string            `json:"status"`
		Error  string            `json:"error"`
		Tools  []json.RawMessage `json:"tools"`
	}
	var wrapped struct {
		McpServers []entry `json:"mcpServers"`
		Servers    []entry `json:"mcp_servers"`
	}
	var list []entry
	if json.Unmarshal(raw, &wrapped) == nil {
		list = append(wrapped.McpServers, wrapped.Servers...)
	} else {
		_ = json.Unmarshal(raw, &list)
	}
	var out []acp.InspectMcpServer
	for _, e := range list {
		name := strings.TrimSpace(e.Name)
		if name == "" {
			continue
		}
		out = append(out, acp.InspectMcpServer{
			Name:      name,
			Status:    normalizeClaudeMcpStatus(e.Status),
			ToolCount: len(e.Tools),
			Error:     strings.TrimSpace(e.Error),
		})
	}
	return out
}

// ParseClaudeContextSources reads the instruction / memory files and the skills from a get_context_usage reply.
// A part the reply does not carry is nil (unknown).
func ParseClaudeContextSources(raw json.RawMessage) (memory, skills *acp.InspectContextList) {
	var parsed struct {
		MemoryFiles *[]struct {
			Path   string `json:"path"`
			Type   string `json:"type"`
			Tokens uint64 `json:"tokens"`
		} `json:"memoryFiles"`
		Skills *struct {
			SkillFrontmatter []struct {
				Name       string `json:"name"`
				Source     string `json:"source"`
				PluginName string `json:"pluginName"`
				Path       string `json:"path"`
				Tokens     uint64 `json:"tokens"`
			} `json:"skillFrontmatter"`
		} `json:"skills"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return nil, nil
	}
	if parsed.MemoryFiles != nil {
		memory = &acp.InspectContextList{Items: make([]acp.InspectContextItem, 0, len(*parsed.MemoryFiles))}
		for _, f := range *parsed.MemoryFiles {
			kind, scope := claudeMemoryKind(f.Type)
			memory.Items = append(memory.Items, acp.InspectContextItem{
				Kind: kind, Name: filepath.Base(f.Path), Path: f.Path, Scope: scope, Tokens: f.Tokens,
			})
		}
	}
	if parsed.Skills != nil {
		skills = &acp.InspectContextList{Items: make([]acp.InspectContextItem, 0, len(parsed.Skills.SkillFrontmatter))}
		for _, sk := range parsed.Skills.SkillFrontmatter {
			scope := sk.Source
			if sk.PluginName != "" {
				scope = "plugin · " + sk.PluginName
			}
			skills.Items = append(skills.Items, acp.InspectContextItem{
				Kind: "skill", Name: sk.Name, Path: sk.Path, Scope: scope, Tokens: sk.Tokens,
			})
		}
	}
	return memory, skills
}

// claudeMemoryKind maps Claude Code's memory file types: AutoMem / TeamMem are memory the agent keeps, the rest
// (Managed, User, Project, Local) are CLAUDE.md instruction files.
func claudeMemoryKind(t string) (kind, scope string) {
	switch t {
	case "AutoMem":
		return "memory", "auto"
	case "TeamMem":
		return "memory", "team"
	default:
		return "instructions", strings.ToLower(t)
	}
}
