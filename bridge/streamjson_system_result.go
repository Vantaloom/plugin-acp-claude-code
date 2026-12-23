package bridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

func (b *Bridge) handleClaudeSystemFrame(s *claudeSession, rawLine []byte) {
	var sys struct {
		Subtype    string   `json:"subtype"`
		Status     string   `json:"status"`
		Model      string   `json:"model"`
		Tools      []string `json:"tools"`
		McpServers []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"mcp_servers"`
		Attempt     int             `json:"attempt"`
		MaxRetries  int             `json:"max_retries"`
		ErrorStatus *int            `json:"error_status"`
		Error       json.RawMessage `json:"error"`
		ToolUseID   string          `json:"tool_use_id"`
		TaskID      string          `json:"task_id"`
		OutputFile  string          `json:"output_file"`
		Usage       struct {
			TotalTokens uint64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(rawLine, &sys) != nil {
		return
	}
	switch sys.Subtype {
	case "task_started":
		if taskID, foreground := s.noteTaskStarted(rawLine); foreground {
			go b.followForegroundOutput(s, taskID)
		}
		return
	case "task_updated":
		s.noteTaskUpdated(rawLine)
		return
	case "background_tasks_changed":
		s.noteRunningTasks(rawLine)
		return
	}
	if sys.Subtype == "task_notification" {
		s.noteTaskOutputFile(sys.TaskID, sys.OutputFile)
		s.noteTaskEnded(sys.TaskID, sys.Status)
		if id := strings.TrimSpace(sys.ToolUseID); id != "" {
			// On streaming gateways the assistant frames can carry zero
			// usage. The final task notification reports the last turn's
			// measured tokens, including the cached input. It also fires for
			// commands, which must not open a child conversation.
			if used := sys.Usage.TotalTokens; used > 0 {
				s.mu.Lock()
				_, child := s.runningSubagents[id]
				s.mu.Unlock()
				if child {
					b.emitUpdate(s.id, map[string]any{"sessionUpdate": "usage_update", "used": used, "_meta": map[string]any{acp.MetaParentToolCallID: id}})
				}
			}
			b.onTaskNotification(s, id, sys.Status)
		}
		return
	}
	if sys.Subtype == "status" && strings.EqualFold(strings.TrimSpace(sys.Status), "compacting") {
		b.emitUpdate(s.id, map[string]any{
			"sessionUpdate": "context_compaction",
			"title":         "正在压缩上下文…",
			"status":        "in_progress",
			"_meta":         map[string]any{"trigger": "claude"},
		})
		return
	}
	if sys.Subtype == "compact_boundary" {
		b.onCompactBoundary(s, rawLine) // compaction.go
		return
	}
	if sys.Subtype == "init" && (sys.Tools != nil || sys.McpServers != nil) {
		s.mu.Lock()
		if sys.Tools != nil {
			s.initTools = sys.Tools
		}
		if sys.McpServers != nil {
			s.initMcpServers = make([]acp.InspectMcpServer, 0, len(sys.McpServers))
			for _, srv := range sys.McpServers {
				if strings.TrimSpace(srv.Name) != "" {
					s.initMcpServers = append(s.initMcpServers, acp.InspectMcpServer{
						Name:   strings.TrimSpace(srv.Name),
						Status: normalizeClaudeMcpStatus(srv.Status),
					})
				}
			}
		}
		s.mu.Unlock()
	}
	if sys.Subtype == "init" && strings.TrimSpace(sys.Model) != "" {
		m := strings.TrimSpace(sys.Model)
		if m != "<synthetic>" {
			b.emitUpdate(s.id, map[string]any{
				"sessionUpdate": "session_model_resolved",
				"_meta":         map[string]any{"modelId": m},
			})
		}
		return
	}
	if sys.Subtype == "api_retry" {
		httpStatus := 0
		if sys.ErrorStatus != nil && *sys.ErrorStatus > 0 {
			httpStatus = *sys.ErrorStatus
		}
		errSummary := parseControlErrorString(sys.Error)
		switch {
		case httpStatus == 0 && (errSummary == "" || errSummary == "unknown"):
			errSummary = "和模型服务的连接断了，回复没有收完"
		case errSummary == "":
			errSummary = "API request failed"
		}
		detail := errSummary
		if httpStatus >= 400 && httpStatus != 424 && !strings.Contains(detail, strconv.Itoa(httpStatus)) {
			detail = fmt.Sprintf("HTTP %d: %s", httpStatus, detail)
		}
		s.mu.Lock()
		ts := s.activeTurn
		if ts != nil {
			ts.lastAPIErrorText = detail
			if httpStatus > 0 {
				ts.lastAPIErrorStatus = httpStatus
			}
		}
		s.mu.Unlock()
		if ts == nil {
			return
		}
		// A model with a gateway policy already consumed its HTTP retry budget.
		// Keep CLI-only transport recovery and both native tracks independent.
		viaGateway := !b.opts.OfficialTrack && !b.opts.DirectTrack
		hard := httpStatus == 400 || httpStatus == 401 || httpStatus == 403 || httpStatus == 404 || httpStatus == 422 || httpStatus == 424
		if viaGateway && (hard || (ts.gatewayRetriesHTTP && httpStatus >= 400) || sys.Attempt > gatewayRetries) {
			b.abortActiveTurnWithError(s, detail)
			return
		}
		maxR := sys.MaxRetries
		if viaGateway && (maxR <= 0 || maxR > gatewayRetries) {
			maxR = gatewayRetries
		}
		b.emitUpdate(s.id, map[string]any{
			"sessionUpdate": "api_retry",
			"content":       acp.TextBlock(detail),
			"_meta": map[string]any{
				"attempt":    max(1, sys.Attempt),
				"maxRetries": maxR,
				"httpStatus": httpStatus,
			},
		})
	}
}

// gatewayRetries is how often the CLI may repeat a refused request behind the gateway; it waits 0.5, 1, 2, 4, 8 s.
const gatewayRetries = 5

func (b *Bridge) handleClaudeResultFrame(s *claudeSession, subtype string, baseIsErr bool, baseResult string, rawLine []byte) {
	var resEnv struct {
		TerminalReason string   `json:"terminal_reason"`
		APIError       string   `json:"api_error"`
		Errors         []string `json:"errors"`
		ModelUsage     map[string]struct {
			ContextWindow uint64 `json:"contextWindow"`
		} `json:"modelUsage"`
	}
	_ = json.Unmarshal(rawLine, &resEnv)
	for model, mu := range resEnv.ModelUsage {
		s.mu.Lock()
		// Sub-agents and side requests run on other models.
		own := len(resEnv.ModelUsage) == 1 || model == s.resolvedModel || model == s.modelID
		s.mu.Unlock()
		if own && mu.ContextWindow > 0 {
			s.mu.Lock()
			window := b.measuredWindow(s.modelID, mu.ContextWindow)
			s.lastContextWindow = window
			used := s.lastContextUsed
			s.mu.Unlock()
			if used > 0 {
				b.emitUpdate(s.id, map[string]any{
					"sessionUpdate": "usage_update",
					"used":          used,
					"size":          window,
				})
			}
			break
		}
	}

	s.mu.Lock()
	ts := s.activeTurn
	isCompactTurn := ts != nil && ts.isCompactTurn
	emittedAnyText := ts != nil && ts.emittedAnyText
	var priorAPIErr, goalAckText string
	var priorAPIStatus int
	if ts != nil {
		priorAPIErr = strings.TrimSpace(ts.lastAPIErrorText)
		priorAPIStatus = ts.lastAPIErrorStatus
		goalAckText = strings.TrimSpace(ts.goalAck)
	}
	s.activeTurn = nil
	s.markTurnDrainedLocked()
	s.mu.Unlock()

	if ts == nil {
		return
	}

	isErr := baseIsErr ||
		strings.EqualFold(strings.TrimSpace(resEnv.TerminalReason), "api_error") ||
		strings.TrimSpace(resEnv.APIError) != "" ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(subtype)), "error") ||
		(!emittedAnyText && strings.TrimSpace(baseResult) == "" && priorAPIErr != "")

	if !isErr && !isCompactTurn && !emittedAnyText && strings.TrimSpace(baseResult) != "" && strings.TrimSpace(baseResult) != goalAckText {
		b.emitUpdate(s.id, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       acp.TextBlock(baseResult),
		})
	}
	out := turnOutcome{isErr: isErr}
	if isErr {
		out.errMsg = strings.TrimSpace(baseResult)
		if out.errMsg == "" {
			out.errMsg = priorAPIErr
		}
		if out.errMsg == "" && len(resEnv.Errors) > 0 {
			out.errMsg = strings.TrimSpace(strings.Join(resEnv.Errors, "; "))
		}
		if out.errMsg == "" && strings.TrimSpace(resEnv.APIError) != "" {
			out.errMsg = "claude api_error: " + strings.TrimSpace(resEnv.APIError)
		}
		if out.errMsg == "" {
			out.errMsg = "claude turn failed (" + subtype + ")"
		}
		if priorAPIStatus >= 400 && priorAPIStatus != 424 && !strings.Contains(out.errMsg, strconv.Itoa(priorAPIStatus)) {
			out.errMsg = fmt.Sprintf("HTTP %d: %s", priorAPIStatus, out.errMsg)
		}
	}
	if ts.agentTurnID != "" {
		b.endAgentTurn(s, ts, out)
		return
	}
	select {
	case ts.doneCh <- out:
	default:
	}
}

func classifyClaudeToolACPKind(toolName string) string {
	lower := strings.ToLower(strings.TrimSpace(toolName))
	if strings.HasPrefix(lower, "mcp__") {
		if idx := strings.LastIndex(lower, "__"); idx >= 0 && idx+2 < len(lower) {
			lower = lower[idx+2:]
		}
	}
	switch lower {
	case "read", "ls", "webfetch", "notebookread", "readmcpresource", "listmcpresources", "vantaloom_read_file",
		"readmcpresourcetool", "listmcpresourcestool", "readmcpresourcedirtool":
		return "read"
	case "glob", "grep", "websearch", "toolsearch", "vantaloom_glob", "vantaloom_grep":
		return "search"
	case "edit", "multiedit", "write", "notebookedit", "vantaloom_edit_file", "vantaloom_write_file":
		return "edit"
	case "enterplanmode", "exitplanmode":
		return "switch_mode"
	case "todowrite", "taskcreate", "taskupdate", "taskget", "tasklist", "askuserquestion", "agent", "task", "listagents", "skill",
		"proposegoal", "setgoal", "sendmessage", "workflow":
		return "think"
	case "schedulewakeup", "croncreate", "crondelete", "cronlist", "enterworktree", "exitworktree", "pushnotification",
		"remotetrigger", "refreshmcptools", "reportfindings", "getgoal", "pausegoal":
		return "other"
	default:
		return "execute"
	}
}

func mapVantaloomModeToClaude(mode string, officialTrack bool) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "auto":
		if officialTrack {
			return "auto"
		}
		return "default"
	case "acceptedits", "accept-edits", "accept_edits", "approval":
		return "acceptEdits"
	case "unrestricted", "turbo", "danger", "bypass", "yolo", "full-auto", "bypasspermissions", "bypass-permissions":
		return "bypassPermissions"
	case "plan":
		return "plan"
	default:
		return "default"
	}
}

func NormalizeClaudeEffort(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "minimal", "low":
		return "low"
	case "medium", "med":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		return "xhigh"
	case "max":
		return "max"
	default:
		return ""
	}
}

func decodeClaudeToolResultContent(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s
	}
	var arr []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &arr) == nil {
		var parts []string
		for _, item := range arr {
			if item.Text != "" {
				parts = append(parts, item.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return string(trimmed)
}
