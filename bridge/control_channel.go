package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

func (s *claudeSession) failPendingControlRequestsLocked(reason string) {
	for reqID, ch := range s.controlWaiters {
		delete(s.controlWaiters, reqID)
		select {
		case ch <- controlReply{isErr: true, errMsg: reason}:
		default:
		}
	}
}

func (b *Bridge) sendControlRequest(
	parentCtx context.Context,
	s *claudeSession,
	prefix string,
	reqBody map[string]any,
	timeout time.Duration,
) (json.RawMessage, error) {
	reqID := fmt.Sprintf("%s_%d", prefix, b.reqSeq.Add(1))
	ch := make(chan controlReply, 1)

	s.mu.Lock()
	if s.controlWaiters == nil {
		s.controlWaiters = make(map[string]chan controlReply)
	}
	s.controlWaiters[reqID] = ch
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.controlWaiters, reqID)
		s.mu.Unlock()
	}()

	if err := s.writeJSONLine(map[string]any{
		"type":       "control_request",
		"request_id": reqID,
		"request":    reqBody,
	}); err != nil {
		return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: fmt.Sprintf("write claude control_request (%s): %v", prefix, err)}
	}

	tCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	select {
	case rep := <-ch:
		if rep.isErr {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: rep.errMsg}
		}
		return rep.payload, nil
	case <-parentCtx.Done():
		return nil, &acp.RPCError{Code: acp.CodeRequestCancelled, Message: parentCtx.Err().Error()}
	case <-tCtx.Done():
		return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: fmt.Sprintf("claude control_request %q timed out", reqBody["subtype"])}
	}
}

func parseControlErrorString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var asStr string
	if json.Unmarshal(trimmed, &asStr) == nil {
		return strings.TrimSpace(asStr)
	}
	var obj struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(trimmed, &obj) == nil {
		if strings.TrimSpace(obj.Message) != "" {
			return strings.TrimSpace(obj.Message)
		}
		if strings.TrimSpace(obj.Error) != "" {
			return strings.TrimSpace(obj.Error)
		}
	}
	return string(trimmed)
}

func (b *Bridge) deliverControlResponse(s *claudeSession, rawLine []byte) {
	var cr struct {
		RequestID string `json:"request_id"`
		Response  struct {
			Subtype   string          `json:"subtype"`
			RequestID string          `json:"request_id"`
			Error     json.RawMessage `json:"error"`
			Response  json.RawMessage `json:"response"`
		} `json:"response"`
	}
	if json.Unmarshal(rawLine, &cr) != nil {
		return
	}
	reqID := strings.TrimSpace(cr.Response.RequestID)
	if reqID == "" {
		reqID = strings.TrimSpace(cr.RequestID)
	}
	if reqID == "" {
		return
	}

	rep := controlReply{payload: cr.Response.Response}
	subtype := strings.ToLower(strings.TrimSpace(cr.Response.Subtype))
	errTxt := parseControlErrorString(cr.Response.Error)
	if errTxt == "" && subtype == "error" {
		errTxt = parseControlErrorString(cr.Response.Response)
	}
	if subtype == "error" || errTxt != "" {
		rep.isErr = true
		if errTxt == "" {
			errTxt = "claude control_request rejected"
		}
		rep.errMsg = errTxt
	}

	s.mu.Lock()
	ch := s.controlWaiters[reqID]
	delete(s.controlWaiters, reqID)
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- rep:
		default:
		}
	}
}

func (b *Bridge) handleControlRequest(s *claudeSession, rawLine []byte) {
	var env struct {
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype   string          `json:"subtype"`
			ToolName  string          `json:"tool_name"`
			ToolUseID string          `json:"tool_use_id"`
			Input     json.RawMessage `json:"input"`
		} `json:"request"`
	}
	if json.Unmarshal(rawLine, &env) != nil || env.RequestID == "" {
		return
	}
	if env.Request.Subtype == "hook_callback" {
		b.handleHookCallback(s, env.RequestID, rawLine)
		return
	}
	if env.Request.Subtype != "can_use_tool" {
		_ = s.writeJSONLine(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": env.RequestID,
				"response":   map[string]any{},
			},
		})
		return
	}

	s.mu.Lock()
	ts := s.activeTurn
	s.mu.Unlock()
	if ts == nil {
		// Turn was cancelled while draining: auto-deny immediately so subprocess finishes unwinding.
		_ = s.writeJSONLine(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": env.RequestID,
				"response": map[string]any{
					"behavior": "deny",
					"message":  "Turn cancelled by user",
				},
			},
		})
		return
	}

	tcID := env.Request.ToolUseID
	if tcID == "" {
		tcID = env.RequestID
	}
	pCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	if env.Request.ToolName == askUserQuestionToolName {
		_ = s.writeJSONLine(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": env.RequestID,
				"response":   b.answerAskUserQuestion(pCtx, s.id, env.Request.Input),
			},
		})
		return
	}

	options := []acp.PermissionOption{
		{OptionID: "allow_once", Name: "Allow", Kind: "allow_once"},
		{OptionID: "allow_always", Name: "Always Allow", Kind: "allow_always"},
		{OptionID: "reject_once", Name: "Reject", Kind: "reject_once"},
	}
	if env.Request.ToolName == exitPlanModeToolName {
		// The plan goes into the flow first; leaving plan mode is decided once, never "always".
		b.showProposedPlan(s.id, env.Request.Input)
		options = []acp.PermissionOption{options[0], options[2]}
	}

	// While the host decides, this call can be reflected on in a fork (fork_reflection.go).
	s.mu.Lock()
	if s.waitingPermission == nil {
		s.waitingPermission = map[string]bool{}
	}
	s.waitingPermission[tcID] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waitingPermission, tcID)
		s.mu.Unlock()
	}()

	var permRes acp.RequestPermissionResult
	err := b.acpPeer.Call(pCtx, acp.MethodSessionRequestPermission, acp.RequestPermissionParams{
		SessionID: s.id,
		ToolCall: acp.PermissionToolCall{
			ToolCallID: tcID,
			Title:      env.Request.ToolName,
			Kind:       classifyClaudeToolACPKind(env.Request.ToolName),
			RawInput:   env.Request.Input,
			Meta:       map[string]any{"toolName": env.Request.ToolName},
		},
		Options: options,
	}, &permRes)

	allowed := err == nil && (permRes.Outcome.OptionID == "allow_once" || permRes.Outcome.OptionID == "allow_always")
	if allowed {
		var origInput any
		_ = json.Unmarshal(env.Request.Input, &origInput)
		if origInput == nil {
			origInput = map[string]any{}
		}
		_ = s.writeJSONLine(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": env.RequestID,
				"response": map[string]any{
					"behavior":     "allow",
					"updatedInput": origInput,
				},
			},
		})
		return
	}

	// The host's auto mode says why it rejected (acp RejectReason): the CLI writes the deny message as this tool_use's
	// tool_result, so the model reads the reason in place of the result (L75).
	message := "Action rejected by user in Vantaloom"
	if err == nil {
		if reason := permRes.RejectReason(); reason != "" {
			message = reason
		}
	}
	_ = s.writeJSONLine(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": env.RequestID,
			"response": map[string]any{
				"behavior": "deny",
				"message":  message,
			},
		},
	})
}

func (b *Bridge) fetchClaudeModelsFromAgent(parentCtx context.Context, s *claudeSession, currentModel string) []acp.SessionConfigOption {
	rawResp := s.awaitInitialize(parentCtx, 2500*time.Millisecond)
	if len(rawResp) == 0 {
		return nil
	}
	// The same initialize reply lists the CLI's slash commands (built-ins, custom commands, skills, MCP prompts).
	b.emitUpdate(s.id, acp.AvailableCommandsUpdate(claudeBridgeCommands(claudeCommandsFromInit(rawResp))))

	var parsed struct {
		Models []struct {
			Value       string `json:"value"`
			ID          string `json:"id"`
			DisplayName string `json:"displayName"`
			Name        string `json:"name"`
			Description string `json:"description"`
			// L87: ModelInfo (sdk coreSchemas.ts): supportsEffort + supportedEffortLevels only on models with levels.
			SupportsEffort        *bool    `json:"supportsEffort"`
			SupportedEffortLevels []string `json:"supportedEffortLevels"`
		} `json:"models"`
	}
	if json.Unmarshal(rawResp, &parsed) != nil || len(parsed.Models) == 0 {
		return nil
	}
	// A Claude Code that reports levels marks every model that has them; one that never does says nothing.
	reportsEfforts := false
	for _, m := range parsed.Models {
		reportsEfforts = reportsEfforts || m.SupportsEffort != nil
	}
	var choices []acp.SessionConfigChoice
	seen := make(map[string]struct{})
	for _, m := range parsed.Models {
		val := strings.TrimSpace(m.Value)
		if val == "" {
			val = strings.TrimSpace(m.ID)
		}
		if val == "" {
			continue
		}
		if _, dup := seen[val]; dup {
			continue
		}
		seen[val] = struct{}{}
		lbl := strings.TrimSpace(m.DisplayName)
		if lbl == "" {
			lbl = strings.TrimSpace(m.Name)
		}
		if lbl == "" {
			lbl = val
		}
		choice := acp.SessionConfigChoice{
			Value:       val,
			Name:        lbl,
			Label:       lbl,
			Description: strings.TrimSpace(m.Description),
		}
		if reportsEfforts {
			var levels []string
			if m.SupportsEffort != nil && *m.SupportsEffort {
				levels = m.SupportedEffortLevels
			}
			// Claude Code does not say which level it uses by default.
			choice.Meta = acp.ModelEffortsMeta(levels, "")
		}
		choices = append(choices, choice)
	}
	if len(choices) == 0 {
		return nil
	}
	cur := strings.TrimSpace(currentModel)
	if cur == "" {
		cur = choices[0].Value
	}
	return []acp.SessionConfigOption{{
		ID:           "model",
		Name:         "Model",
		Category:     "model",
		Type:         "select",
		CurrentValue: cur,
		Options:      choices,
	}}
}
