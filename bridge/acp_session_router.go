package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

const methodSessionRollback = "session/rollback"

type sessionRollbackParams struct {
	SessionID       string   `json:"sessionId"`
	RoundID         string   `json:"roundId"`
	Inclusive       bool     `json:"inclusive"`
	RemainingRounds int      `json:"remainingRounds"`
	DroppedTurns    int      `json:"droppedTurns"`
	KeptRoundIDs    []string `json:"keptRoundIds,omitempty"`
}

type sessionRollbackResult struct {
	Handled bool `json:"handled"`
}

func (b *Bridge) registerACPHandlers() {
	b.acpPeer.Handle(acp.MethodInitialize, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.InitializeParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		b.clientForms.Store(acp.ClientSupportsFormElicitation(p.ClientCapabilities))
		b.clientInbox.Store(acp.ClientSupportsInbox(p.ClientCapabilities))
		caps := &acp.AgentCapabilities{
			LoadSession: false,
			PromptCapabilities: &acp.PromptCapabilities{
				Image:           true,
				EmbeddedContext: true,
			},
			McpCapabilities: &acp.McpCapabilities{
				HTTP: true,
			},
			Providers: json.RawMessage(`{}`),
			SessionCapabilities: map[string]any{
				"additionalDirectories": map[string]any{},
				"close":                 map[string]any{},
				"rollback":              map[string]any{},
			},
			Meta: acp.WithEffortCapabilities(
				acp.WithAgentInitiatedTurns(map[string]any{acp.AgentMetaPermissionRejectReason: true}),
				"effort",
				true,
			),
		}
		if b.supportsDangerReflection() {
			caps.Meta = acp.DangerReflectionCaps(caps.Meta, true)
		} else {
			caps.Meta = acp.WithLiveEffortSubset(caps.Meta, []string{"low", "medium", "high", "xhigh"})
		}
		return acp.InitializeResult{
			ProtocolVersion:   acp.V1ProtocolVersion(),
			AgentInfo:         acp.PeerInfo{Name: "claude-code-go-bridge", Title: "Claude Code", Version: "3.2.0"},
			AgentCapabilities: caps,
			Capabilities:      caps,
		}, nil
	})

	b.acpPeer.Handle(acp.MethodProvidersSet, func(_ context.Context, raw json.RawMessage) (any, error) {
		if b.opts.OfficialTrack {
			return map[string]any{}, nil
		}
		var p acp.ProviderSetParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		if strings.TrimSpace(p.BaseURL) == "" {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "baseUrl is required"}
		}
		b.mu.Lock()
		b.gwURL = strings.TrimSpace(p.BaseURL)
		b.mu.Unlock()
		return map[string]any{}, nil
	})

	b.registerInspect()
	b.registerTaskHandlers()

	b.acpPeer.Handle(acp.MethodVantaloomDangerReflection, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.DangerReflectionParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		s := b.getSession(p.SessionID)
		if s == nil {
			return acp.DangerReflectionResult{Unsupported: "unknown session"}, nil
		}
		return b.reflectInFork(ctx, s, p), nil
	})

	b.acpPeer.Handle(methodSessionRollback, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p sessionRollbackParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		s := b.getSession(strings.TrimSpace(p.SessionID))
		if s == nil {
			return sessionRollbackResult{Handled: false}, nil
		}
		targetRound := strings.TrimSpace(p.RoundID)
		if targetRound == "" {
			return sessionRollbackResult{Handled: false}, nil
		}
		s.mu.Lock()
		if s.activeTurn != nil {
			s.mu.Unlock()
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "cannot rollback while turn is active"}
		}
		cliSID := strings.TrimSpace(s.cliSessionID)
		idx := -1
		for i := len(s.roundAnchors) - 1; i >= 0; i-- {
			if s.roundAnchors[i].roundID == targetRound {
				idx = i
				break
			}
		}
		if idx < 0 || cliSID == "" {
			s.mu.Unlock()
			return sessionRollbackResult{Handled: false}, nil
		}
		anchor := s.roundAnchors[idx]
		var targetUUID string
		if p.Inclusive {
			targetUUID = anchor.preAssistantUUID
			s.roundAnchors = append([]claudeRoundAnchor(nil), s.roundAnchors[:idx]...)
		} else {
			targetUUID = anchor.postAssistantUUID
			s.roundAnchors = append([]claudeRoundAnchor(nil), s.roundAnchors[:idx+1]...)
		}
		if targetUUID == "" {
			// Rolled back before the first turn: next turn spawns a fresh session cleanly.
			s.resumeSessionID = ""
			s.resumeAtUUID = ""
			s.cliSessionID = ""
			s.lastAssistantUUID = ""
		} else {
			s.resumeSessionID = cliSID
			s.resumeAtUUID = targetUUID
			s.lastAssistantUUID = targetUUID
		}
		s.mu.Unlock()
		s.stopProcess()
		return sessionRollbackResult{Handled: true}, nil
	})

	b.acpPeer.Handle(acp.MethodSessionNew, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionNewParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sid := fmt.Sprintf("claude-sess-%d", b.sessSeq.Add(1))
		modelID := ""
		modeID := ""
		effort := ""
		mcpCfg := b.opts.MCPConfigPath
		if p.Meta != nil {
			if v, ok := p.Meta["modelId"].(string); ok {
				modelID = strings.TrimSpace(v)
			}
			if v, ok := p.Meta["modeId"].(string); ok {
				modeID = strings.TrimSpace(v)
			}
			if v, ok := p.Meta["effort"].(string); ok {
				effort = NormalizeClaudeEffort(v)
			}
			if v, ok := p.Meta["mcpConfigPath"].(string); ok && strings.TrimSpace(v) != "" {
				mcpCfg = strings.TrimSpace(v)
			}
		}
		sysAppend := ""
		preserveFingerprint := b.opts.OfficialTrack || b.opts.DirectTrack || !b.opts.StripNativeTools
		if !preserveFingerprint && p.SystemPrompt != nil && strings.TrimSpace(p.SystemPrompt.Content) != "" {
			sysAppend = strings.TrimSpace(p.SystemPrompt.Content)
		}
		sess := &claudeSession{
			id:             sid,
			cwd:            strings.TrimSpace(p.Cwd),
			addDirs:        p.AdditionalDirectories,
			modelID:        modelID,
			modeID:         modeID,
			effort:         effort,
			sysAppend:      sysAppend,
			mcpCfgPath:     mcpCfg,
			controlWaiters: make(map[string]chan controlReply),
		}
		b.mu.Lock()
		b.sessions[sid] = sess
		b.mu.Unlock()

		var cfgOpts []acp.SessionConfigOption
		if b.ensureClaudeProcess(sess) == nil {
			cfgOpts = b.fetchClaudeModelsFromAgent(ctx, sess, modelID)
		}
		return acp.SessionNewResult{
			SessionID:     sid,
			ConfigOptions: cfgOpts,
		}, nil
	})

	b.acpPeer.Handle(acp.MethodSessionSetMode, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionSetModeParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		if strings.TrimSpace(p.SessionID) == "" || strings.TrimSpace(p.ModeID) == "" {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId and modeId are required"}
		}
		s := b.getSession(p.SessionID)
		if s == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + p.SessionID}
		}
		s.mu.Lock()
		changed := s.modeID != p.ModeID
		hasProc := s.mp != nil
		s.mu.Unlock()
		if changed && hasProc {
			if _, err := b.sendControlRequest(ctx, s, "mode", map[string]any{
				"subtype": "set_permission_mode",
				"mode":    mapVantaloomModeToClaude(p.ModeID, b.opts.OfficialTrack),
			}, 5*time.Second); err != nil {
				return nil, err
			}
		}
		s.mu.Lock()
		s.modeID = p.ModeID
		if changed && hasProc {
			s.planTurn = false
		}
		s.mu.Unlock()
		return map[string]any{}, nil
	})

	b.acpPeer.Handle(acp.MethodSessionSetConfig, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionSetConfigOptionParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		if strings.TrimSpace(p.SessionID) == "" {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId is required"}
		}
		s := b.getSession(p.SessionID)
		if s == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + p.SessionID}
		}
		val, ok := p.Value.(string)
		if !ok {
			val = fmt.Sprint(p.Value)
		}
		val = strings.TrimSpace(val)

		switch strings.ToLower(strings.TrimSpace(p.ConfigID)) {
		case "model":
			if val == "" {
				return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "configId \"model\" requires a non-empty string value"}
			}
			s.mu.Lock()
			hasProc := s.mp != nil
			s.mu.Unlock()
			if hasProc && val != "default" {
				targetModel := val
				if b.opts.DirectTrack {
					if idx := strings.Index(targetModel, "::"); idx >= 0 && idx+2 < len(targetModel) {
						targetModel = targetModel[idx+2:]
					}
				}
				if _, err := b.sendControlRequest(ctx, s, "model", map[string]any{
					"subtype": "set_model",
					"model":   targetModel,
				}, 5*time.Second); err != nil {
					return nil, err
				}
			}
			s.mu.Lock()
			s.modelID = val
			s.mu.Unlock()

		case "effort", "reasoning_effort":
			normEff := ""
			if val != "" && val != "default" {
				normEff = NormalizeClaudeEffort(val)
				if normEff == "" {
					return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: fmt.Sprintf("invalid effort value %q", val)}
				}
			}
			s.mu.Lock()
			hasProc := s.mp != nil
			prevEff := s.effort
			inTurn := s.activeTurn != nil || s.turnInFlight
			busyTasks := s.hasRunningTasksLocked()
			cliSID := strings.TrimSpace(s.cliSessionID)
			s.mu.Unlock()
			if normEff == prevEff {
				return map[string]any{}, nil
			}
			if !hasProc {
				s.mu.Lock()
				s.effort = normEff
				s.mu.Unlock()
				return map[string]any{}, nil
			}
			if normEff == "low" || normEff == "medium" || normEff == "high" || normEff == "xhigh" {
				if _, err := b.sendControlRequest(ctx, s, "effort", map[string]any{
					"subtype":  "apply_flag_settings",
					"settings": map[string]any{"effortLevel": normEff},
				}, 5*time.Second); err != nil {
					return nil, err
				}
				s.mu.Lock()
				s.effort = normEff
				s.mu.Unlock()
				return map[string]any{}, nil
			}
			if inTurn || busyTasks || !b.keepsSessionFile() || cliSID == "" {
				return nil, &acp.RPCError{
					Code:    acp.CodeEffortDeferredToNextTurn,
					Message: "claude max/default effort switch requires a clean turn boundary",
				}
			}
			s.mu.Lock()
			s.effort = normEff
			s.resumeSessionID = cliSID
			s.mu.Unlock()
			s.stopProcess()

		default:
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: fmt.Sprintf("unsupported configId %q", p.ConfigID)}
		}
		return map[string]any{}, nil
	})

	b.acpPeer.OnNotify(acp.MethodSessionCancel, func(_ context.Context, raw json.RawMessage) {
		var p acp.SessionCancelParams
		if json.Unmarshal(raw, &p) == nil && strings.TrimSpace(p.SessionID) != "" {
			if s := b.getSession(p.SessionID); s != nil {
				b.cancelActiveTurn(s)
			}
		}
	})

	b.acpPeer.Handle(acp.MethodSessionCancel, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionCancelParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		if strings.TrimSpace(p.SessionID) == "" {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId is required"}
		}
		s := b.getSession(p.SessionID)
		if s == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + p.SessionID}
		}
		b.cancelActiveTurn(s)
		return map[string]any{}, nil
	})

	b.acpPeer.Handle(acp.MethodSessionClose, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionCloseParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		sid := strings.TrimSpace(p.SessionID)
		if sid == "" {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId is required"}
		}
		b.mu.Lock()
		s := b.sessions[sid]
		delete(b.sessions, sid)
		b.mu.Unlock()
		if s == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + sid}
		}
		s.stopProcess()
		return map[string]any{}, nil
	})

	b.registerACPPromptAndQuotaHandlers()
}
