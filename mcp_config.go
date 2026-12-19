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

// materializeClaudeMCPConfig writes the "vantaloom" HTTP MCP server into a private `--mcp-config` file for the claude
// CLI bridge — every track. What the server lists follows the host's mount scope: in official subscription the tools a
// user could add as an MCP server themselves (G6), on a direct endpoint (cross_agent_tools_only) the cross-agent tools,
// on the gateway all of them.
func materializeClaudeMCPConfig(req *acphostv1.PrepareLaunchRequest, draft *adapterkit.LaunchDraft) error {
	ep := req.GetHttpMcpEndpoint()
	if ep == nil || strings.TrimSpace(ep.GetUrl()) == "" {
		return nil
	}
	rtDir := strings.TrimSpace(req.GetRuntimeDataDir())
	if rtDir == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("runtime_data_dir is required to materialize claude MCP config"))
	}
	headers := map[string]string{}
	for _, h := range ep.GetHeaders() {
		if strings.TrimSpace(h.GetName()) != "" {
			headers[h.GetName()] = h.GetValue()
		}
	}
	rawMCP, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"vantaloom": map[string]any{
				"type":    "http",
				"url":     ep.GetUrl(),
				"headers": headers,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("marshal claude MCP config: %w", err)
	}
	mcpFile := filepath.Join(rtDir, fmt.Sprintf("claude-mcp-%d.json", time.Now().UnixNano()))
	if err := adapterkit.WritePrivateFile(mcpFile, rawMCP); err != nil {
		return fmt.Errorf("write claude MCP config %q: %w", mcpFile, err)
	}
	draft.Env = append(draft.Env, "VTL_CLAUDE_MCP_CONFIG="+mcpFile)
	draft.SessionNewMeta["mcpConfigPath"] = mcpFile
	draft.EphemeralCleanupPaths = append(draft.EphemeralCleanupPaths, mcpFile)
	return nil
}
