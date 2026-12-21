package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

func (b *Bridge) registerACPPromptAndQuotaHandlers() {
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
				detail = fmt.Sprintf("%d -> %d tokens", preUsed, postUsed)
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

		if err := b.waitTurnDrainBeforePrompt(reqCtx, s); err != nil {
			return nil, err
		}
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

		turnRoundID := ""
		if p.Meta != nil {
			if rid, ok := p.Meta["roundId"].(string); ok {
				turnRoundID = strings.TrimSpace(rid)
			}
		}

		s.mu.Lock()
		preAssistantUUID := s.lastAssistantUUID
		s.turnSeq++
		ts := &activeTurnState{
			seq:       s.turnSeq,
			seenTools: make(map[string]string),
			doneCh:    make(chan turnOutcome, 1),
		}
		s.markTurnStartedLocked(ts)
		s.goalClearRequested = false
		s.mu.Unlock()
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
			if !out.cancelled && !out.isErr && ts.lastAssistantUUID != "" {
				s.lastAssistantUUID = ts.lastAssistantUUID
				if turnRoundID != "" {
					s.roundAnchors = append(s.roundAnchors, claudeRoundAnchor{
						roundID:           turnRoundID,
						preAssistantUUID:  preAssistantUUID,
						postAssistantUUID: ts.lastAssistantUUID,
					})
				}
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
