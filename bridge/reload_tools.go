package bridge

import (
	"context"
	"time"
)

// The host's Vantaloom MCP mount also carries the MCP servers the user installed in Vantaloom. When that set
// changed, the host flags the next prompt with _meta["vantaloom/reloadTools"] (acp.MetaReloadTools); the CLI lists
// MCP tools only when it connects, so before that turn the bridge has it reconnect the "vantaloom" server
// (`control_request mcp_reconnect`), which re-lists the tools — no process restart, Claude's own context stays.
// Only ever at the start of a user turn (the host never sends it mid-turn).

const vantaloomMCPServerName = "vantaloom"

func (b *Bridge) reconnectVantaloomMCP(ctx context.Context, s *claudeSession) error {
	s.mu.Lock()
	mounted := s.mcpCfgPath != ""
	s.mu.Unlock()
	if !mounted {
		return nil
	}
	_, err := b.sendControlRequest(ctx, s, "mcp_reconnect", map[string]any{
		"subtype":    "mcp_reconnect",
		"serverName": vantaloomMCPServerName,
	}, 30*time.Second)
	return err
}
