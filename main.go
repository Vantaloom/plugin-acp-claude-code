// Binary `vantaloom-plugin-acp-claude-code` is a standalone, hot-replaceable ACP client adapter plugin
// providing `acp.adapter.claude-code` for Anthropic `Claude Code` (and any user-configured launch alias):
//   - Built-in Pure-Go ACP Bridge (`--bridge-claude-stdio`): drives official `claude` (or user-configured launch alias)
//     directly over `--input-format stream-json --output-format stream-json --no-session-persistence`
//     with ZERO Node.js / `@zed-industries/claude-agent-acp` dependency and ZERO scattered `.jsonl` files!
//   - Dual-Track Compliance Isolation:
//   - `OFFICIAL_SUBSCRIPTION`: 100% unmodified native tools, native system prompt, and ambient OAuth
//     credentials (zero `ANTHROPIC_BASE_URL` / zero `--disallowedTools` / `SAFE_PROMPT_HANDOFF` relay).
//   - `CUSTOM_GATEWAY`: routes through Vantaloom `ModelGatewayService` + L1 native tool stripping.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"connectrpc.com/connect"

	"vantaloom.dev/plugins/acp-claude-code/bridge"
	"vantaloom.dev/plugins/acp-claude-code/transcript"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
	"vantaloom.dev/sdk/go/llmwire"
)

const flagBridgeClaudeStdio = "--bridge-claude-stdio"

func formatAnthropicCustomHeadersEnv(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		if strings.TrimSpace(k) != "" {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var lines []string
	for _, k := range keys {
		ck := strings.TrimSpace(k)
		val := strings.ReplaceAll(strings.ReplaceAll(headers[k], "\r", ""), "\n", "")
		lines = append(lines, ck+": "+val)
	}
	return strings.Join(lines, "\n")
}

func claudeExtraSearchDirs() []string {
	home, _ := os.UserHomeDir()
	return claudeExtraSearchDirsFor(runtime.GOOS, home, os.Getenv("LOCALAPPDATA"), os.Getenv("APPDATA"))
}

func claudeExtraSearchDirsFor(goos, home, localAppData, appData string) []string {
	var dirs []string
	if strings.TrimSpace(home) != "" {
		dirs = append(dirs,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".claude", "local"),
			filepath.Join(home, ".claude", "local", "node_modules", ".bin"),
			filepath.Join(home, ".claude", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
		)
	}
	switch goos {
	case "windows":
		if strings.TrimSpace(localAppData) != "" {
			dirs = append(dirs,
				filepath.Join(localAppData, "Programs", "Claude", "bin"),
				filepath.Join(localAppData, "Microsoft", "WinGet", "Links"),
			)
		}
		if strings.TrimSpace(appData) != "" {
			dirs = append(dirs, filepath.Join(appData, "npm"))
		}
	case "darwin":
		dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	default:
		dirs = append(dirs, "/usr/local/bin", "/snap/bin")
	}
	return dirs
}

func detectClaudeOfficialSubscription() (bool, string) {
	home, _ := os.UserHomeDir()
	return detectClaudeOfficialSubscriptionFor(os.Getenv("CLAUDE_CONFIG_DIR"), home)
}

func detectClaudeOfficialSubscriptionFor(claudeCfgEnv, home string) (bool, string) {
	type probe struct {
		path  string
		label string
	}
	var probes []probe
	if cfg := strings.TrimSpace(claudeCfgEnv); cfg != "" {
		probes = append(probes,
			probe{filepath.Join(cfg, ".credentials.json"), "$CLAUDE_CONFIG_DIR/.credentials.json"},
			probe{filepath.Join(cfg, ".claude.json"), "$CLAUDE_CONFIG_DIR/.claude.json"},
		)
	}
	if strings.TrimSpace(home) != "" {
		probes = append(probes,
			probe{filepath.Join(home, ".claude", ".credentials.json"), "~/.claude/.credentials.json"},
			probe{filepath.Join(home, ".claude.json"), "~/.claude.json"},
		)
	}
	for _, p := range probes {
		if st, err := os.Stat(p.path); err == nil && !st.IsDir() && st.Size() > 2 {
			return true, p.label
		}
	}
	return false, ""
}

func claudeCodeAdapterSpec() adapterkit.Spec {
	return adapterkit.Spec{
		DirectURLShape:             llmwire.CLIURLHostRoot,
		PluginID:                   "official.acp-claude-code",
		RuntimeID:                  "claude-code",
		DisplayName:                "Claude Code",
		SortOrder:                  10,
		GovernanceTier:             acphostv1.AgentGovernanceTier_AGENT_GOVERNANCE_TIER_L1_STRIPPABLE,
		CandidateBins:              []string{"claude", "claude-agent-acp", "claude-code-acp"},
		DefaultArgs:                nil,
		ExtraSearchDirs:            claudeExtraSearchDirs,
		DetectOfficialSubscription: detectClaudeOfficialSubscription,
		SupportsMcpOverACP:         true,
		SupportsGatewayOverride:    true,
		SupportsDirectEndpoint:     true,
		InstallHint:                "npm i -g @anthropic-ai/claude-code",
		ResolveDownload:            resolveClaudeDownload,
		InstallSources:             claudeInstallSources,
		// L42: tested range (docs/agent-toolsets.md measured 2.1.337; 2.1.348 at L42).
		MinVersion:                   "2.1.337",
		MaxTestedVersion:             "2.1.348",
		VersionedBins:                []string{"claude"},
		SupportsSessionImport:        true,
		SupportsSessionExport:        true,
		SupportsHistoryRelay:         true,
		SupportsOfficialSubscription: true,
		HasBuiltinACPBridge:          true,
		HasNativeGoal:                true,
		DefaultTrackMode:             acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION,
		OfficialRelayStrategy:        acphostv1.HistoryRelayStrategy_HISTORY_RELAY_STRATEGY_SAFE_PROMPT_HANDOFF,
		CustomRelayStrategy:          acphostv1.HistoryRelayStrategy_HISTORY_RELAY_STRATEGY_SAFE_PROMPT_HANDOFF,
		SubscriptionProbeRelPaths: []string{
			".claude/.credentials.json",
			".claude.json",
		},
		WorkspaceRuleFiles:              []string{"CLAUDE.md", ".claude/CLAUDE.md", "CLAUDE.local.md"},
		MCPMountPrefixes:                claudeMCPMountPrefixes,
		ToolAssimilationRules:           claudeToolAssimilationRules,
		ListContextSources:              claudeContextSources,
		ListContextSourcesForWorkspaces: claudeWorkspaceAutoMemories,
		CustomizeLaunch: func(_ context.Context, req *acphostv1.PrepareLaunchRequest, draft *adapterkit.LaunchDraft) error {
			isOfficial := draft.EffectiveTrackMode == acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION
			isDirect := draft.EffectiveTrackMode == acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT
			// L75: the CLI's own auto mode guards "auto" on the official subscription (「有的全用他们的」); every other track
			// uses the host's auto mode (the CLI asks for each command, builtin.auto-approval answers).
			draft.NativeAutoMode = isOfficial
			draft.RelayStrategy = acphostv1.HistoryRelayStrategy_HISTORY_RELAY_STRATEGY_SAFE_PROMPT_HANDOFF

			reqModel := strings.TrimSpace(req.GetModelId())
			if isDirect {
				if idx := strings.Index(reqModel, "::"); idx >= 0 && idx+2 < len(reqModel) {
					reqModel = reqModel[idx+2:]
				}
			}
			reqMode := strings.TrimSpace(req.GetModeId())
			reqEffort := bridge.NormalizeClaudeEffort(req.GetEffort())

			// Outside the official subscription the CLI runs on a config directory Vantaloom owns, never the user's
			// ~/.claude: plan files, todos, state and settings stay with the conversation.
			effectiveCfgDir := ""
			if !isOfficial {
				cfgDir, err := isolatedClaudeConfigDir(req)
				if err != nil {
					return err
				}
				effectiveCfgDir = cfgDir
				draft.Env = append(draft.Env, "CLAUDE_CONFIG_DIR="+cfgDir)
			} else if realCfg, err := claudeConfigDir(); err == nil {
				effectiveCfgDir = realCfg
			}

			if rtDir := strings.TrimSpace(req.GetRuntimeDataDir()); rtDir != "" {
				draft.SessionNewMeta["runtimeDataDir"] = rtDir
				if resumeSID, nativeReady := bridge.PrepareNativeResume(rtDir, effectiveCfgDir); nativeReady {
					if resumeSID != "" {
						draft.SessionNewMeta["resumeCliSessionId"] = resumeSID
					}
					draft.SessionNewMeta["nativeSnapshotRestored"] = true
					draft.RelayStrategy = acphostv1.HistoryRelayStrategy_HISTORY_RELAY_STRATEGY_NATIVE_IN_MEMORY
				}
			}

			if reqModel != "" {
				draft.SessionNewMeta["modelId"] = reqModel
			}
			if reqMode != "" {
				draft.SessionNewMeta["modeId"] = reqMode
			}
			if reqEffort != "" {
				draft.SessionNewMeta["effort"] = reqEffort
			}

			// Mode A: Native `claude` CLI OR user-configured launch alias
			// -> run built-in pure-Go `--bridge-claude-stdio` (`--no-session-persistence`, 0 `.jsonl` scatter!)
			if bridge.IsNativeClaudeOrAliasCLI(draft.ExecutablePath) {
				selfExe, err := os.Executable()
				if err != nil {
					return err
				}
				underlyingBin := draft.ExecutablePath
				if len(draft.AliasPrefixArgs) > 0 {
					rawPfx, err := json.Marshal(draft.AliasPrefixArgs)
					if err != nil {
						return fmt.Errorf("marshal claude alias prefix args: %w", err)
					}
					draft.Env = append(draft.Env, "VTL_CLAUDE_PREFIX_ARGS="+string(rawPfx))
				}
				draft.ExecutablePath = selfExe
				draft.Args = []string{flagBridgeClaudeStdio, underlyingBin}
				draft.ForceHTTPMCP = true
				draft.OmitMcpInSessionNew = true

				if !req.GetContextSyncDisabled() {
					// H12: user-level MCP servers are unified under Vantaloom's MCP mount; strip Claude's own .claude.json /
					// .mcp.json servers across all tracks so they are never double-loaded.
					draft.Env = append(draft.Env, "VTL_CLAUDE_STRICT_MCP=1")
				}

				if isOfficial {
					draft.Env = append(draft.Env, "VTL_CLAUDE_OFFICIAL_TRACK=1")
					// G6: Vantaloom's MCP (orchestration, browser, installed servers) the way a user adds one
					// (--mcp-config, asked about like any of their MCP tools) and its skills as a session plugin.
					draft.ReloadToolsInPlace = true
					if err := materializeClaudeMCPConfig(req, draft); err != nil {
						return err
					}
					if err := materializeClaudeSkillOverrides(req, draft); err != nil {
						return err
					}
					return materializeClaudeSkillsPlugin(req, draft)
				}
				if isDirect {
					directURL := strings.TrimSpace(req.GetDirectBaseUrl())
					if directURL == "" {
						return connect.NewError(connect.CodeInvalidArgument, errors.New("claude-code DIRECT_ENDPOINT requires a non-empty direct_base_url"))
					}
					draft.Env = append(draft.Env,
						"VTL_CLAUDE_DIRECT_TRACK=1",
						"VTL_CLAUDE_DIRECT_URL="+directURL,
					)
					if apiKey := strings.TrimSpace(req.GetDirectApiKey()); apiKey != "" {
						draft.Env = append(draft.Env, "VTL_CLAUDE_DIRECT_KEY="+apiKey)
					}
					if len(req.GetDirectHeaders()) > 0 {
						rawHdrs, err := json.Marshal(req.GetDirectHeaders())
						if err != nil {
							return fmt.Errorf("marshal claude direct headers: %w", err)
						}
						draft.Env = append(draft.Env, "VTL_CLAUDE_DIRECT_HEADERS="+string(rawHdrs))
					}
					// Claude keeps its own work tools; the mount carries only Vantaloom's cross-agent tools
					// (installed MCP servers, memory, MCP install), minus Vantaloom Task Mode (L82: Claude has native /goal).
					draft.CrossAgentToolsOnly = true
					draft.MountOmitTools = []string{"vantaloom_task_mode", "vantaloom_task_plan", "vantaloom_task_should"}
					draft.ReloadToolsInPlace = true
					if !nativeWebSearchWorks(directURL) {
						// H11 (web_search_mount.go): WebSearch needs Anthropic's API; the plugin's search instead.
						draft.Env = append(draft.Env, "VTL_CLAUDE_NATIVE_SEARCH_OFF=1")
						draft.MountExtraTools = []string{pluginWebSearchTool}
					}
					return materializeClaudeMCPConfig(req, draft)
				}

				// Custom / Gateway Track: attach Vantaloom HTTP MCP config + optional gateway & native tool strip
				draft.ReloadToolsInPlace = true
				draft.MountOmitTools = gatewayOmittedWebTools() // H11: its own WebSearch (gateway-fulfilled) and WebFetch
				if err := materializeClaudeMCPConfig(req, draft); err != nil {
					return err
				}
				if req.GetStripNativeTools() {
					draft.Env = append(draft.Env, "VTL_CLAUDE_STRIP_NATIVE=1")
				}
				if gw := strings.TrimRight(strings.TrimSpace(req.GetGatewayBaseUrl()), "/"); gw != "" {
					draft.Env = append(draft.Env, "VTL_CLAUDE_GATEWAY_URL="+gw)
				}
				applyClaudeSubagentModels(req, draft, true)
				return nil
			}

			// Mode B: External `claude-agent-acp` / `claude-code-acp` wrapper
			if reqModel != "" && reqModel != "default" {
				draft.Args = append(draft.Args, "--model", reqModel)
			}
			if reqEffort != "" {
				draft.Args = append(draft.Args, "--effort", reqEffort)
			}

			if isOfficial {
				// G6: the wrapper takes MCP servers from session/new, as for any MCP server the user adds.
				draft.OmitMcpInSessionNew = false
			} else if isDirect {
				draft.CrossAgentToolsOnly = true
				draft.MountOmitTools = []string{"vantaloom_task_mode", "vantaloom_task_plan", "vantaloom_task_should"}
				directURL := llmwire.NormalizeCLIBaseURL(req.GetDirectBaseUrl(), llmwire.CLIURLHostRoot)
				if directURL == "" {
					return connect.NewError(connect.CodeInvalidArgument, errors.New("claude-code DIRECT_ENDPOINT requires a non-empty direct_base_url"))
				}
				if !nativeWebSearchWorks(directURL) {
					// H11 (web_search_mount.go): WebSearch needs Anthropic's API; the plugin's search instead.
					draft.SessionNewMeta["claudeCode"] = map[string]any{
						"options": map[string]any{"disallowedTools": []string{"WebSearch"}},
					}
					draft.MountExtraTools = []string{pluginWebSearchTool}
				}
				draft.Env = append(draft.Env, "ANTHROPIC_BASE_URL="+directURL)
				if apiKey := strings.TrimSpace(req.GetDirectApiKey()); apiKey != "" {
					draft.Env = append(draft.Env, "ANTHROPIC_AUTH_TOKEN="+apiKey)
				}
				if hdrEnv := formatAnthropicCustomHeadersEnv(req.GetDirectHeaders()); hdrEnv != "" {
					draft.Env = append(draft.Env, "ANTHROPIC_CUSTOM_HEADERS="+hdrEnv)
				}
			} else if !isOfficial {
				draft.MountOmitTools = gatewayOmittedWebTools() // H11: its own WebSearch (gateway-fulfilled) and WebFetch
				if req.GetStripNativeTools() {
					draft.SessionNewMeta["disableBuiltInTools"] = true
					draft.SessionNewMeta["claudeCode"] = map[string]any{
						"options": map[string]any{
							"disallowedTools": []string{
								"Read", "Write", "Edit", "NotebookEdit",
								"Bash", "PowerShell", "Glob", "Grep",
								"TaskOutput", "TaskStop", "Agent(Explore)",
							},
						},
					}
				}
				if gw := strings.TrimRight(strings.TrimSpace(req.GetGatewayBaseUrl()), "/"); gw != "" {
					draft.UseProvidersSetRPC = true
					draft.ProvidersSetAPIType = adapterkit.FirstNonEmpty(req.GetGatewayApiType(), "anthropic")
					draft.ProvidersSetBaseURL = gw
				}
				applyClaudeSubagentModels(req, draft, false)
			}
			return nil
		},
		ListExternalSessions:  listClaudeSessions,
		ImportExternalSession: importClaudeSession,
		ExportExternalSession: func(_ context.Context, req *acphostv1.AcpAdapterServiceExportExternalSessionRequest) (*acphostv1.AcpAdapterServiceExportExternalSessionResponse, error) {
			sid := strings.TrimSpace(req.GetConversationId())
			dest, written, err := transcript.ExportClaudeTranscript(
				req.GetDestinationPath(),
				sid,
				req.GetTitle(),
				req.GetCwd(),
				req.GetRounds(),
			)
			if err != nil {
				return nil, err
			}
			return &acphostv1.AcpAdapterServiceExportExternalSessionResponse{
				ExportedSessionId: sid,
				ExportedPath:      dest,
				BytesWritten:      written,
			}, nil
		},
	}
}

func main() {
	for i := 1; i < len(os.Args); i++ {
		if os.Args[i] == flagBridgeClaudeStdio && i+1 < len(os.Args) {
			claudeBin := os.Args[i+1]
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			_ = bridge.ServeStdio(ctx, bridge.Options{
				ClaudeExecutablePath: claudeBin,
				OfficialTrack:        os.Getenv("VTL_CLAUDE_OFFICIAL_TRACK") == "1",
				DirectTrack:          os.Getenv("VTL_CLAUDE_DIRECT_TRACK") == "1",
				GatewayBaseURL:       os.Getenv("VTL_CLAUDE_GATEWAY_URL"),
				DirectBaseURL:        os.Getenv("VTL_CLAUDE_DIRECT_URL"),
				DirectAPIKey:         os.Getenv("VTL_CLAUDE_DIRECT_KEY"),
				DirectHeadersJSON:    os.Getenv("VTL_CLAUDE_DIRECT_HEADERS"),
				StripNativeTools:     os.Getenv("VTL_CLAUDE_STRIP_NATIVE") == "1",
				NativeSearchOff:      os.Getenv("VTL_CLAUDE_NATIVE_SEARCH_OFF") == "1",
				MCPConfigPath:        os.Getenv("VTL_CLAUDE_MCP_CONFIG"),
				StrictMCPConfig:      os.Getenv("VTL_CLAUDE_STRICT_MCP") == "1",
				SettingsFilePath:     os.Getenv("VTL_CLAUDE_SETTINGS_FILE"),
				PluginDir:            os.Getenv("VTL_CLAUDE_PLUGIN_DIR"),
				SubagentEnvJSON:      os.Getenv("VTL_CLAUDE_SUBAGENT_ENV"),
			})
			return
		}
	}

	adapterkit.RunAdapterPlugin(claudeCodeAdapterSpec())
}
