package bridge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

func (b *Bridge) readClaudeStreamLoop(s *claudeSession, r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		b.handleClaudeFrame(s, line)
	}
}

func (b *Bridge) handleClaudeFrame(s *claudeSession, rawLine []byte) {
	var base struct {
		Type            string `json:"type"`
		Subtype         string `json:"subtype"`
		SessionID       string `json:"session_id"`
		RequestID       string `json:"request_id"`
		IsError         bool   `json:"is_error"`
		Result          string `json:"result"`
		ParentToolUseID string `json:"parent_tool_use_id"`
	}
	if json.Unmarshal(rawLine, &base) != nil {
		return
	}
	// A sub-agent's frame (Agent / Task tool) belongs to the sub-agent's own conversation (subagent_frames.go).
	if base.ParentToolUseID != "" {
		b.handleSubagentFrame(s, base.Type, base.ParentToolUseID, rawLine)
		return
	}
	if base.SessionID != "" {
		b.noteClaudeSessionID(s, base.SessionID)
	}

	switch base.Type {
	case "active_goal":
		b.onActiveGoal(s, rawLine) // goals.go
		return

	case "command_lifecycle":
		b.onCommandLifecycle(s, rawLine) // agent_turns.go
		return

	case "stream_event":
		// Model output with no turn running and none draining: a turn the CLI started by itself (agent_turns.go).
		b.beginAgentTurn(s, acp.AgentTurnTriggerAgent, "", "")
		var env struct {
			Event struct {
				Type    string `json:"type"`
				Message struct {
					Model string `json:"model"`
				} `json:"message"`
				ContentBlock struct {
					Type string `json:"type"`
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"content_block"`
				Delta struct {
					Type     string `json:"type"`
					Text     string `json:"text"`
					Thinking string `json:"thinking"`
				} `json:"delta"`
			} `json:"event"`
		}
		if json.Unmarshal(rawLine, &env) != nil {
			return
		}
		s.mu.Lock()
		ts := s.activeTurn
		if ts == nil {
			// Draining an interrupted turn: suppress stale stream chunks.
			s.mu.Unlock()
			return
		}
		switch env.Event.Type {
		case "message_start":
			ts.lastAPIErrorText = ""
			ts.lastAPIErrorStatus = 0
			resolvedModel := strings.TrimSpace(env.Event.Message.Model)
			if resolvedModel != "" && resolvedModel != "<synthetic>" {
				s.mu.Unlock()
				b.emitUpdate(s.id, map[string]any{
					"sessionUpdate": "session_model_resolved",
					"_meta":         map[string]any{"modelId": resolvedModel},
				})
				return
			}
		case "content_block_start":
			ts.lastAPIErrorText = ""
			ts.lastAPIErrorStatus = 0
			if env.Event.ContentBlock.Type == "tool_use" && env.Event.ContentBlock.ID != "" {
				tID := env.Event.ContentBlock.ID
				tName := env.Event.ContentBlock.Name
				ts.seenTools[tID] = tName
				s.mu.Unlock()
				b.emitUpdate(s.id, map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    tID,
					"title":         tName,
					"kind":          classifyClaudeToolACPKind(tName),
					"status":        "in_progress",
					"_meta":         map[string]any{"toolName": tName},
				})
				return
			}
		case "content_block_delta":
			ts.lastAPIErrorText = ""
			ts.lastAPIErrorStatus = 0
			switch env.Event.Delta.Type {
			case "thinking_delta":
				if env.Event.Delta.Thinking != "" {
					ts.sawThoughtDelta = true
					s.mu.Unlock()
					b.emitUpdate(s.id, map[string]any{
						"sessionUpdate": "agent_thought_chunk",
						"content":       acp.TextBlock(env.Event.Delta.Thinking),
					})
					return
				}
			case "text_delta":
				if env.Event.Delta.Text != "" {
					ts.sawTextDelta = true
					ts.emittedAnyText = true
					s.mu.Unlock()
					b.emitUpdate(s.id, map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       acp.TextBlock(env.Event.Delta.Text),
					})
					return
				}
			}
		}
		s.mu.Unlock()

	case "assistant":
		var env struct {
			Error             string `json:"error"`
			APIError          string `json:"api_error"`
			IsAPIErrorMessage bool   `json:"is_api_error_message"`
			Message           struct {
				Model string `json:"model"`
				Usage *struct {
					InputTokens              uint64 `json:"input_tokens"`
					OutputTokens             uint64 `json:"output_tokens"`
					CacheReadInputTokens     uint64 `json:"cache_read_input_tokens"`
					CacheCreationInputTokens uint64 `json:"cache_creation_input_tokens"`
				} `json:"usage"`
				Content []struct {
					Type     string          `json:"type"`
					Text     string          `json:"text"`
					Thinking string          `json:"thinking"`
					ID       string          `json:"id"`
					Name     string          `json:"name"`
					Input    json.RawMessage `json:"input"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(rawLine, &env) != nil {
			return
		}
		b.beginAgentTurn(s, acp.AgentTurnTriggerAgent, "", "") // agent_turns.go: no-op while a turn runs or drains
		// A background command's line is only here (background_tasks.go); a task call's input waits for its result
		// (task_list.go).
		for _, blk := range env.Message.Content {
			if blk.Type == "tool_use" {
				s.noteToolCommand(blk.ID, blk.Input)
				s.noteTaskInput(blk.ID, blk.Name, blk.Input)
			}
		}
		apiError := env.IsAPIErrorMessage || strings.TrimSpace(env.APIError) != "" || strings.TrimSpace(env.Error) != ""
		if apiError || env.Message.Model == "<synthetic>" {
			var parts []string
			for _, blk := range env.Message.Content {
				if blk.Type == "text" && strings.TrimSpace(blk.Text) != "" {
					parts = append(parts, strings.TrimSpace(blk.Text))
				}
			}
			errText := strings.Join(parts, "\n")
			// The CLI's reply to /goal is `<synthetic>` too, but no error (goals.go, L81).
			if !apiError {
				if snap, ok := goalAck(errText); ok {
					s.mu.Lock()
					if s.activeTurn != nil {
						s.activeTurn.goalAck = errText
					}
					s.mu.Unlock()
					b.onGoalAck(s, snap)
					return
				}
			}
			if errText == "" {
				errText = strings.TrimSpace(env.APIError)
				if errText == "" {
					errText = strings.TrimSpace(env.Error)
				}
			}
			s.mu.Lock()
			if s.activeTurn != nil && errText != "" {
				s.activeTurn.lastAPIErrorText = errText
			}
			s.mu.Unlock()
			return
		}
		s.mu.Lock()
		ts := s.activeTurn
		if ts == nil {
			s.mu.Unlock()
			return
		}
		turnSeq := ts.seq
		sawText := ts.sawTextDelta
		sawThought := ts.sawThoughtDelta
		ts.sawTextDelta = false
		ts.sawThoughtDelta = false
		ts.lastAPIErrorText = ""
		ts.lastAPIErrorStatus = 0
		s.mu.Unlock()

		if resolvedModel := strings.TrimSpace(env.Message.Model); resolvedModel != "" && resolvedModel != "<synthetic>" {
			b.emitUpdate(s.id, map[string]any{
				"sessionUpdate": "session_model_resolved",
				"_meta":         map[string]any{"modelId": resolvedModel},
			})
		}
		if env.Message.Usage != nil {
			u := env.Message.Usage
			foldedUsed := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens + u.OutputTokens
			if foldedUsed > 0 {
				s.mu.Lock()
				s.lastContextUsed = foldedUsed
				win := s.lastContextWindow
				s.mu.Unlock()
				upd := map[string]any{
					"sessionUpdate": "usage_update",
					"used":          foldedUsed,
				}
				if win > 0 {
					upd["size"] = win
				}
				b.emitUpdate(s.id, upd)
			}
		}

		for _, blk := range env.Message.Content {
			s.mu.Lock()
			stillSameTurn := s.activeTurn != nil && s.activeTurn.seq == turnSeq
			s.mu.Unlock()
			if !stillSameTurn {
				return
			}
			switch blk.Type {
			case "thinking":
				if !sawThought && blk.Thinking != "" {
					b.emitUpdate(s.id, map[string]any{
						"sessionUpdate": "agent_thought_chunk",
						"content":       acp.TextBlock(blk.Thinking),
					})
				}
			case "text":
				if !sawText && blk.Text != "" {
					s.mu.Lock()
					if s.activeTurn != nil && s.activeTurn.seq == turnSeq {
						s.activeTurn.emittedAnyText = true
					}
					s.mu.Unlock()
					b.emitUpdate(s.id, map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       acp.TextBlock(blk.Text),
					})
				}
			case "tool_use":
				if blk.ID == "" {
					continue
				}
				s.mu.Lock()
				alreadyStarted := false
				if s.activeTurn != nil && s.activeTurn.seq == turnSeq {
					_, alreadyStarted = s.activeTurn.seenTools[blk.ID]
					s.activeTurn.seenTools[blk.ID] = blk.Name
				}
				s.mu.Unlock()

				updateType := "tool_call"
				if alreadyStarted {
					updateType = "tool_call_update"
				}
				var parsedInput any
				_ = json.Unmarshal(blk.Input, &parsedInput)
				b.emitUpdate(s.id, map[string]any{
					"sessionUpdate": updateType,
					"toolCallId":    blk.ID,
					"title":         blk.Name,
					"kind":          classifyClaudeToolACPKind(blk.Name),
					"status":        "in_progress",
					"rawInput":      parsedInput,
					"_meta":         map[string]any{"toolName": blk.Name},
				})
			}
		}

	case "user":
		// A background sub-agent's end (<task-notification>) — whether or not a turn is running.
		var raw struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(rawLine, &raw) == nil {
			if ends := taskNotificationEnds(raw.Message.Content); len(ends) > 0 {
				b.emitSubagentEnds(s, ends)
			}
			// A notification the CLI hands the model with no turn running starts the turn it wakes (agent_turns.go).
			b.beginTurnForNotification(s, raw.Message.Content)
		}
		var env struct {
			Message struct {
				Content []struct {
					Type      string          `json:"type"`
					ToolUseID string          `json:"tool_use_id"`
					Content   json.RawMessage `json:"content"`
					IsError   bool            `json:"is_error"`
				} `json:"content"`
			} `json:"message"`
			// ToolUseResult: the tool's structured result (one tool result per message); the task list reads it.
			ToolUseResult json.RawMessage `json:"tool_use_result"`
		}
		if json.Unmarshal(rawLine, &env) != nil {
			return
		}
		toolResults := 0
		for _, blk := range env.Message.Content {
			if blk.Type == "tool_result" {
				toolResults++
			}
		}
		for _, blk := range env.Message.Content {
			if blk.Type != "tool_result" || blk.ToolUseID == "" {
				continue
			}
			s.endLiveOutput(blk.ToolUseID) // before the result: the live output never lands after it
			s.mu.Lock()
			ts := s.activeTurn
			if ts == nil {
				s.mu.Unlock()
				return
			}
			tName := ts.seenTools[blk.ToolUseID]
			s.mu.Unlock()

			outText := decodeClaudeToolResultContent(blk.Content)
			st := "completed"
			if blk.IsError {
				st = "failed"
			}
			if !blk.IsError && isClaudeSubagentTool(tName) {
				b.emitSubagentReport(s, blk.ToolUseID, outText)
			}
			meta := map[string]any{}
			if tName != "" {
				meta["toolName"] = tName
			}
			b.emitUpdate(s.id, map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    blk.ToolUseID,
				"status":        st,
				"rawOutput":     outText,
				"_meta":         meta,
			})
			var structured json.RawMessage
			if toolResults == 1 {
				structured = env.ToolUseResult
			}
			b.onTaskResult(s, blk.ToolUseID, tName, structured, outText, blk.IsError) // task_list.go
		}
		b.syncNativeDirs(s)

	case "control_request":
		go b.handleControlRequest(s, rawLine)

	case "control_response":
		b.deliverControlResponse(s, rawLine)

	case "rate_limit_event":
		if w, ok := ParseClaudeRateLimitEventFrame(rawLine); ok {
			b.emitUpdate(s.id, map[string]any{
				"sessionUpdate": "quota_update",
				"windows":       []acp.QuotaWindow{w},
			})
		}

	case "system":
		var sys struct {
			Subtype    string   `json:"subtype"`
			Status     string   `json:"status"`
			Model      string   `json:"model"`
			Tools      []string `json:"tools"`
			McpServers []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			} `json:"mcp_servers"`
			Attempt         int             `json:"attempt"`
			MaxRetries      int             `json:"max_retries"`
			ErrorStatus     *int            `json:"error_status"`
			Error           json.RawMessage `json:"error"`
			CompactMetadata *struct {
				Trigger   string `json:"trigger"`
				PreTokens uint64 `json:"pre_tokens"`
			} `json:"compact_metadata"`
			ToolUseID  string `json:"tool_use_id"`
			TaskID     string `json:"task_id"`
			OutputFile string `json:"output_file"`
		}
		if json.Unmarshal(rawLine, &sys) != nil {
			return
		}
		// The CLI's own background commands (background_tasks.go).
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
		// A background task ended (Claude Code 2.1.278 stream-json: system/task_notification with the dispatching
		// tool_use_id): a background sub-agent's mirror ends with it (E1 M24).
		if sys.Subtype == "task_notification" {
			s.noteTaskOutputFile(sys.TaskID, sys.OutputFile)
			s.noteTaskEnded(sys.TaskID, sys.Status)
			if id := strings.TrimSpace(sys.ToolUseID); id != "" {
				b.emitSubagentEnds(s, map[string]string{id: sys.Status})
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
			var preTok uint64
			trig := "auto"
			if sys.CompactMetadata != nil {
				preTok = sys.CompactMetadata.PreTokens
				if strings.TrimSpace(sys.CompactMetadata.Trigger) != "" {
					trig = strings.TrimSpace(sys.CompactMetadata.Trigger)
				}
			}
			detail := ""
			if preTok > 0 {
				detail = fmt.Sprintf("压缩前 %d tokens", preTok)
			}
			b.emitUpdate(s.id, map[string]any{
				"sessionUpdate": "context_compaction",
				"title":         "上下文已压缩",
				"detail":        detail,
				"status":        "completed",
				"_meta": map[string]any{
					"trigger":   trig,
					"preTokens": preTok,
				},
			})
			return
		}
		if sys.Subtype == "init" && (sys.Tools != nil || sys.McpServers != nil) {
			s.mu.Lock()
			if sys.Tools != nil {
				s.initTools = sys.Tools // the tools Claude Code offers the model (for _vantaloom/session/inspect)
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
				// Report the session's resolved active model ID without overwriting the full subscription model list!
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
			if errSummary == "" {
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
			// Fail fast immediately on hard non-retryable HTTP statuses or once 2 retry attempts have already run
			// so Claude Code never stalls 180 seconds across 10 exponential-backoff retries!
			if httpStatus == 400 || httpStatus == 401 || httpStatus == 403 || httpStatus == 404 || httpStatus == 422 || httpStatus == 424 || sys.Attempt > 2 {
				b.abortActiveTurnWithError(s, detail)
				return
			}
			maxR := 2
			if sys.MaxRetries > 0 && sys.MaxRetries < maxR {
				maxR = sys.MaxRetries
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

	case "result":
		var resEnv struct {
			TerminalReason string   `json:"terminal_reason"`
			APIError       string   `json:"api_error"`
			Errors         []string `json:"errors"`
			ModelUsage     map[string]struct {
				ContextWindow uint64 `json:"contextWindow"`
			} `json:"modelUsage"`
		}
		_ = json.Unmarshal(rawLine, &resEnv)
		for _, mu := range resEnv.ModelUsage {
			if mu.ContextWindow > 0 {
				s.mu.Lock()
				s.lastContextWindow = mu.ContextWindow
				used := s.lastContextUsed
				s.mu.Unlock()
				if used > 0 {
					b.emitUpdate(s.id, map[string]any{
						"sessionUpdate": "usage_update",
						"used":          used,
						"size":          mu.ContextWindow,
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

		// If `ts == nil`, this `"result"` frame belongs to a cancelled/interrupted turn that was draining;
		// consume it silently so it NEVER leaks into or terminates a subsequent turn!
		if ts == nil {
			return
		}

		isErr := base.IsError ||
			strings.EqualFold(strings.TrimSpace(resEnv.TerminalReason), "api_error") ||
			strings.TrimSpace(resEnv.APIError) != "" ||
			strings.HasPrefix(strings.ToLower(strings.TrimSpace(base.Subtype)), "error") ||
			(!emittedAnyText && strings.TrimSpace(base.Result) == "" && priorAPIErr != "")

		// A /goal turn's result repeats the CLI's reply to the command: the goal row says it already (goals.go).
		if !isErr && !isCompactTurn && !emittedAnyText && strings.TrimSpace(base.Result) != "" && strings.TrimSpace(base.Result) != goalAckText {
			b.emitUpdate(s.id, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       acp.TextBlock(base.Result),
			})
		}
		out := turnOutcome{isErr: isErr}
		if isErr {
			out.errMsg = strings.TrimSpace(base.Result)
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
				out.errMsg = "claude turn failed (" + base.Subtype + ")"
			}
			if priorAPIStatus >= 400 && priorAPIStatus != 424 && !strings.Contains(out.errMsg, strconv.Itoa(priorAPIStatus)) {
				out.errMsg = fmt.Sprintf("HTTP %d: %s", priorAPIStatus, out.errMsg)
			}
		}
		if ts.agentTurnID != "" {
			b.endAgentTurn(s, ts, out) // a turn the CLI started: nobody waits on it (agent_turns.go)
			return
		}
		select {
		case ts.doneCh <- out:
		default:
		}
	}
}

func classifyClaudeToolACPKind(toolName string) string {
	lower := strings.ToLower(strings.TrimSpace(toolName))
	// Only an MCP tool's name (mcp__<server>__<tool>) is cut to its tool part (L81).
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

// mapVantaloomModeToClaude picks the CLI's --permission-mode. Vantaloom's 审批模式 ("approval") is Claude's
// acceptEdits: file edits and filesystem commands inside the working directories (rm / mkdir / mv, PowerShell
// Remove-Item…) run without asking, anything else (other commands, paths outside the workspace) comes to acp-host as
// can_use_tool and is put to the user. The official track's 自动模式 is the CLI's own auto classifier.
func mapVantaloomModeToClaude(mode string, officialTrack bool) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "auto":
		if officialTrack {
			return "auto"
		}
		// L75: the host's auto mode reviews every command (JEV + auto approval), so the CLI asks for each one: default
		// (its read-only commands still run unasked; acceptEdits would also wave through file commands like rm / mv in the
		// workspace). Edits come to the host too and are approved there at once.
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

// NormalizeClaudeEffort normalizes Vantaloom reasoning effort strings to Claude CLI `--effort` values.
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
