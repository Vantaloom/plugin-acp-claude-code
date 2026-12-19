package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

func (b *Bridge) emitUpdate(sessionID string, update map[string]any) {
	_ = b.acpPeer.Notify(acp.MethodSessionUpdate, map[string]any{
		"sessionId": sessionID,
		"update":    update,
	})
}

func (b *Bridge) getSession(id string) *claudeSession {
	b.mu.RLock()
	s := b.sessions[strings.TrimSpace(id)]
	b.mu.RUnlock()
	return s
}

func (b *Bridge) cancelActiveTurn(s *claudeSession) {
	b.finishAndInterruptActiveTurn(s, turnOutcome{cancelled: true})
}

func (b *Bridge) abortActiveTurnWithError(s *claudeSession, errMsg string) {
	if strings.TrimSpace(errMsg) == "" {
		errMsg = "claude API request failed"
	}
	b.finishAndInterruptActiveTurn(s, turnOutcome{isErr: true, errMsg: errMsg})
}

func (b *Bridge) finishAndInterruptActiveTurn(s *claudeSession, outcome turnOutcome) {
	if s == nil {
		return
	}
	s.mu.Lock()
	ts := s.activeTurn
	hasProc := s.mp != nil
	var finishedSeq uint64
	hadTools := false
	if ts != nil {
		finishedSeq = ts.seq
		hadTools = len(ts.seenTools) > 0
		s.activeTurn = nil
		s.drainingSeq = finishedSeq
		select {
		case ts.doneCh <- outcome:
		default:
		}
	}
	s.mu.Unlock()

	if !hasProc || finishedSeq == 0 {
		return
	}

	// Send `interrupt` control_request asynchronously. When tools (`Bash`) were running, always wait
	// for the real trailing `"result"` frame (or `waitTurnDrainBeforePrompt`'s process-recycle deadline)
	// so late `tool_result` / `error_during_execution` frames from Windows `taskkill` NEVER leak into the next turn!
	go func(seq uint64, waitForResultOnly bool) {
		intCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = b.sendControlRequest(intCtx, s, "intr", map[string]any{"subtype": "interrupt"}, 2*time.Second)
		if !waitForResultOnly {
			time.AfterFunc(1500*time.Millisecond, func() {
				s.mu.Lock()
				if s.activeTurn == nil && s.turnInFlight && s.drainingSeq == seq {
					s.markTurnDrainedLocked()
				}
				s.mu.Unlock()
			})
		}
	}(finishedSeq, hadTools)
}

func (b *Bridge) waitTurnDrainBeforePrompt(ctx context.Context, s *claudeSession) error {
	s.mu.Lock()
	if !s.turnInFlight {
		s.mu.Unlock()
		return nil
	}
	waitCh := s.drainSignal
	s.mu.Unlock()
	if waitCh == nil {
		return nil
	}

	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()

	select {
	case <-waitCh:
		return nil
	case <-ctx.Done():
		return &acp.RPCError{Code: acp.CodeRequestCancelled, Message: "cancelled"}
	case <-timer.C:
		// Subprocess failed to drain interrupted turn within 3s: recycle stateless `--no-session-persistence`
		// subprocess so a wedged turn's late `"result"` frame can NEVER corrupt the new turn!
		s.stopProcess()
		return b.ensureClaudeProcess(s)
	}
}

func buildClaudeUserContentBlocks(prompt []acp.ContentBlock) []map[string]any {
	var out []map[string]any
	for _, blk := range prompt {
		switch strings.ToLower(strings.TrimSpace(blk.Type)) {
		case "", "text":
			if blk.Text != "" {
				out = append(out, map[string]any{
					"type": "text",
					"text": blk.Text,
				})
			}

		case "image":
			if rawB64 := strings.TrimSpace(blk.Data); rawB64 != "" {
				mt := strings.TrimSpace(blk.MimeType)
				if strings.HasPrefix(rawB64, "data:") {
					if comma := strings.IndexByte(rawB64, ','); comma > 0 {
						hdr := rawB64[5:comma]
						if semi := strings.IndexByte(hdr, ';'); semi > 0 {
							mt = hdr[:semi]
						}
						rawB64 = rawB64[comma+1:]
					}
				}
				if mt == "" {
					mt = "image/png"
				}
				out = append(out, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": mt,
						"data":       rawB64,
					},
				})
				continue
			}
			uri := strings.TrimSpace(blk.URI)
			if strings.HasPrefix(uri, "data:") {
				if comma := strings.IndexByte(uri, ','); comma > 0 {
					mt := strings.TrimSpace(blk.MimeType)
					hdr := uri[5:comma]
					if semi := strings.IndexByte(hdr, ';'); semi > 0 && hdr[:semi] != "" {
						mt = hdr[:semi]
					}
					if mt == "" {
						mt = "image/png"
					}
					out = append(out, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mt,
							"data":       uri[comma+1:],
						},
					})
				}
				continue
			}
			if uri != "" {
				out = append(out, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type": "url",
						"url":  uri,
					},
				})
			}

		case "resource":
			var res struct {
				URI      string `json:"uri"`
				MimeType string `json:"mimeType"`
				Text     string `json:"text"`
				Blob     string `json:"blob"`
			}
			if len(blk.Resource) > 0 && json.Unmarshal(blk.Resource, &res) == nil {
				mt := strings.TrimSpace(res.MimeType)
				if mt == "" {
					mt = strings.TrimSpace(blk.MimeType)
				}
				if strings.HasPrefix(strings.ToLower(mt), "image/") && strings.TrimSpace(res.Blob) != "" {
					out = append(out, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mt,
							"data":       strings.TrimSpace(res.Blob),
						},
					})
					continue
				}
				uri := strings.TrimSpace(res.URI)
				if uri == "" {
					uri = strings.TrimSpace(blk.URI)
				}
				body := res.Text
				if body == "" {
					body = blk.Text
				}
				out = append(out, map[string]any{
					"type": "text",
					"text": fmt.Sprintf("<attached_resource uri=%q mimeType=%q>\n%s\n</attached_resource>", uri, mt, body),
				})
			} else if blk.Text != "" || blk.URI != "" {
				out = append(out, map[string]any{
					"type": "text",
					"text": fmt.Sprintf("<attached_resource uri=%q>%s</attached_resource>", blk.URI, blk.Text),
				})
			}

		case "resource_link":
			label := blk.Name
			if label == "" {
				label = blk.Title
			}
			txt := fmt.Sprintf("<attached_resource_link uri=%q name=%q mimeType=%q/>", blk.URI, label, blk.MimeType)
			if blk.Text != "" {
				txt += "\n" + blk.Text
			}
			out = append(out, map[string]any{
				"type": "text",
				"text": txt,
			})
		}
	}
	return out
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
			},
			// A rejected can_use_tool carries the host's reason as the deny message (control_channel.go); the turns the CLI
			// starts by itself (/loop, cron, Monitor) are reported (agent_turns.go, L81).
			Meta: acp.WithEffortCapabilities(
				acp.WithAgentInitiatedTurns(map[string]any{acp.AgentMetaPermissionRejectReason: true}),
				"effort",
				true,
			),
		}
		if b.keepsSessionFile() {
			// Gateway / direct tracks: danger reflection in an official fork of the session (fork_reflection.go); the
			// fork keeps the session's tool list, so the 「裁决」 tool comes written at the end of the question.
			caps.Meta = acp.DangerReflectionCaps(caps.Meta, true)
		} else {
			// Official `--no-session-persistence` has no disk session to `--resume` inside the bridge: `low..xhigh` switch
			// live via `apply_flag_settings`, while `max` or resetting back to default asks the host for a between-turn respawn.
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
			// L92 (verified on Claude Code 2.1.351): `apply_flag_settings` updates `effortLevel` -> `AppState.effortValue`
			// live in-process for low / medium / high / xhigh (both between turns and mid-turn before an interjection step).
			// `max` and resetting back to default (`""`) are CLI-flag / session-scoped in non-internal builds: never abort a
			// running turn or background task; between turns on non-official tracks, stop the idle process and `--resume`
			// the same CLI session id on the next prompt with 100% native transcript preserved.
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

	// Register BOTH `OnNotify` (ACP v1 standard cancellation notification) AND `Handle` (request variant)!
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

	b.acpPeer.Handle(acp.MethodSessionQuota, func(reqCtx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionQuotaParams
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &p)
		}
		var s *claudeSession
		if strings.TrimSpace(p.SessionID) != "" {
			s = b.getSession(p.SessionID)
		}
		if s == nil {
			b.mu.RLock()
			for _, existing := range b.sessions {
				s = existing
				break
			}
			b.mu.RUnlock()
		}
		ephemeral := false
		if s == nil {
			s = &claudeSession{
				id:             fmt.Sprintf("claude-quota-%d", b.sessSeq.Add(1)),
				controlWaiters: make(map[string]chan controlReply),
			}
			ephemeral = true
		}
		if ephemeral {
			defer s.stopProcess()
		}
		return b.queryClaudeQuotaFromAgent(reqCtx, s)
	})

	b.acpPeer.Handle(acp.MethodSessionCompact, func(reqCtx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionCompactParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		s := b.getSession(p.SessionID)
		if s == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown session " + p.SessionID}
		}
		if err := b.ensureClaudeProcess(s); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: err.Error()}
		}
		if err := b.waitTurnDrainBeforePrompt(reqCtx, s); err != nil {
			return nil, err
		}

		s.mu.Lock()
		preUsed := s.lastContextUsed
		s.turnSeq++
		ts := &activeTurnState{
			seq:           s.turnSeq,
			isCompactTurn: true,
			seenTools:     make(map[string]string),
			doneCh:        make(chan turnOutcome, 1),
		}
		s.markTurnStartedLocked(ts)
		s.mu.Unlock()

		b.emitUpdate(s.id, map[string]any{
			"sessionUpdate": "context_compaction",
			"title":         "正在压缩上下文…",
			"status":        "in_progress",
			"_meta":         map[string]any{"trigger": "manual", "preTokens": preUsed},
		})

		cmdText := "/compact"
		if strings.TrimSpace(p.Instructions) != "" {
			cmdText = "/compact " + strings.TrimSpace(p.Instructions)
		}
		userFrame := map[string]any{
			"type": "user",
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{"type": "text", "text": cmdText},
				},
			},
			"session_id":         "default",
			"parent_tool_use_id": nil,
		}
		if err := s.writeJSONLine(userFrame); err != nil {
			s.mu.Lock()
			if s.activeTurn == ts {
				s.activeTurn = nil
				s.markTurnDrainedLocked()
			}
			s.mu.Unlock()
			b.emitUpdate(s.id, map[string]any{
				"sessionUpdate": "context_compaction",
				"title":         "上下文压缩失败",
				"detail":        err.Error(),
				"status":        "failed",
			})
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "write claude /compact frame: " + err.Error()}
		}

		select {
		case out := <-ts.doneCh:
			s.mu.Lock()
			if s.activeTurn == ts {
				s.activeTurn = nil
			}
			s.mu.Unlock()
			if out.cancelled {
				return acp.SessionCompactResult{Compacted: false}, nil
			}
			if out.isErr {
				b.emitUpdate(s.id, map[string]any{
					"sessionUpdate": "context_compaction",
					"title":         "上下文压缩失败",
					"detail":        out.errMsg,
					"status":        "failed",
				})
				return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: out.errMsg}
			}
			postUsed, winTok := b.refreshClaudeContextUsage(reqCtx, s)
			detail := ""
			if preUsed > 0 && postUsed > 0 {
				detail = fmt.Sprintf("%d → %d tokens", preUsed, postUsed)
			}
			b.emitUpdate(s.id, map[string]any{
				"sessionUpdate": "context_compaction",
				"title":         "上下文已压缩",
				"detail":        detail,
				"status":        "completed",
				"_meta": map[string]any{
					"trigger":    "manual",
					"preTokens":  preUsed,
					"postTokens": postUsed,
				},
			})
			return acp.SessionCompactResult{
				Compacted:           true,
				PreTokens:           preUsed,
				PostTokens:          postUsed,
				ContextWindowTokens: winTok,
				SummaryMessage:      detail,
			}, nil

		case <-reqCtx.Done():
			b.cancelActiveTurn(s)
			return nil, &acp.RPCError{Code: acp.CodeRequestCancelled, Message: "cancelled"}
		}
	})

	b.acpPeer.Handle(acp.MethodSessionPrompt, func(reqCtx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionPromptParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		s := b.getSession(p.SessionID)
		if s == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown session " + p.SessionID}
		}
		s.mu.Lock()
		wasRunning := s.mp != nil
		s.mu.Unlock()
		if err := b.ensureClaudeProcess(s); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: err.Error()}
		}

		// Drain any interrupted turn's trailing `"result"` frame BEFORE starting this turn so a cancelled turn's
		// asynchronous `"result"` NEVER prematurely terminates the user's new turn!
		if err := b.waitTurnDrainBeforePrompt(reqCtx, s); err != nil {
			return nil, err
		}
		// The installed MCP servers behind the Vantaloom mount changed since the CLI listed them (reload_tools.go);
		// a CLI started just now has listed the current set already.
		if wasRunning && acp.PromptReloadsTools(p.Meta) {
			if err := b.reconnectVantaloomMCP(reqCtx, s); err != nil {
				return nil, err
			}
		}

		contentBlocks := buildClaudeUserContentBlocks(p.Prompt)
		if len(contentBlocks) == 0 {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "prompt must contain at least one content block"}
		}
		if err := b.applyTurnPermissionMode(reqCtx, s, acp.PromptTurnMode(p.Meta) == acp.TurnModePlan); err != nil {
			return nil, err
		}

		s.mu.Lock()
		s.turnSeq++
		ts := &activeTurnState{
			seq:       s.turnSeq,
			seenTools: make(map[string]string),
			doneCh:    make(chan turnOutcome, 1),
		}
		s.markTurnStartedLocked(ts)
		s.goalClearRequested = false
		s.mu.Unlock()
		// `/goal <condition>` / `/goal clear`: the goal row shows at once (goals.go).
		b.noteGoalCommand(s, p.Prompt)

		userFrame := map[string]any{
			"type": "user",
			"message": map[string]any{
				"role":    "user",
				"content": contentBlocks,
			},
			"session_id":         "default",
			"parent_tool_use_id": nil,
		}
		if err := s.writeJSONLine(userFrame); err != nil {
			s.mu.Lock()
			if s.activeTurn == ts {
				s.activeTurn = nil
				s.markTurnDrainedLocked()
			}
			s.mu.Unlock()
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "write claude stream-json user frame: " + err.Error()}
		}

		select {
		case out := <-ts.doneCh:
			s.mu.Lock()
			if s.activeTurn == ts {
				s.activeTurn = nil
			}
			s.mu.Unlock()
			if out.cancelled {
				return acp.SessionPromptResult{StopReason: "cancelled"}, nil
			}
			if out.isErr {
				return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: out.errMsg}
			}
			_, _ = b.refreshClaudeContextUsage(reqCtx, s)
			return acp.SessionPromptResult{StopReason: "end_turn"}, nil

		case <-reqCtx.Done():
			b.cancelActiveTurn(s)
			return nil, &acp.RPCError{Code: acp.CodeRequestCancelled, Message: "cancelled"}
		}
	})
}
