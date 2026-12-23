package bridge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/proc"
)

func (b *Bridge) readClaudeStreamLoop(s *claudeSession, mp *proc.ManagedProcess, r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		s.mu.Lock()
		current := s.mp == mp
		s.mu.Unlock()
		if !current {
			continue // the last words of a process that was stopped are not part of the next one's turn
		}
		b.handleClaudeFrame(s, line)
	}
}

func (b *Bridge) handleClaudeFrame(s *claudeSession, rawLine []byte) {
	var base struct {
		Type            string `json:"type"`
		Subtype         string `json:"subtype"`
		SessionID       string `json:"session_id"`
		UUID            string `json:"uuid"`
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
	b.settleCompaction(s, base.Type, rawLine) // compaction.go: the frame right after a boundary carries its summary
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
			UUID              string `json:"uuid"`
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
				s.noteStep(strings.TrimSpace(env.UUID), blk.Name, blk.Input)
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
		s.noteHead(env.UUID) // a synthetic reply above is no place to go on from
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
			s.mu.Lock()
			s.resolvedModel = resolvedModel
			s.mu.Unlock()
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
			UUID string `json:"uuid"`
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
		if toolResults > 0 {
			s.noteHead(env.UUID) // a round that fails here did this much
		}
		for _, blk := range env.Message.Content {
			if blk.Type != "tool_result" || blk.ToolUseID == "" {
				continue
			}
			s.endLiveOutput(blk.ToolUseID) // before the result: the live output never lands after it
			s.mu.Lock()
			ts := s.activeTurn
			if ts == nil {
				_, cut := s.runningSubagents[blk.ToolUseID]
				s.mu.Unlock()
				if cut { // the turn was stopped, and the sub-agent it waited for with it
					b.emitSubagentEnds(s, map[string]string{blk.ToolUseID: "killed"})
				}
				continue
			}
			tName := ts.seenTools[blk.ToolUseID]
			if ts.finishedTools == nil {
				ts.finishedTools = map[string]bool{}
			}
			ts.finishedTools[blk.ToolUseID] = true
			s.mu.Unlock()

			outText := decodeClaudeToolResultContent(blk.Content)
			st := "completed"
			if blk.IsError {
				st = "failed"
			}
			var structured json.RawMessage
			if toolResults == 1 {
				structured = env.ToolUseResult
			}
			if isClaudeSubagentTool(tName) {
				b.onSubagentResult(s, blk.ToolUseID, outText, structured, blk.IsError)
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
		b.handleClaudeSystemFrame(s, rawLine)

	case "result":
		b.handleClaudeResultFrame(s, base.Subtype, base.IsError, base.Result, rawLine)
	}
}
