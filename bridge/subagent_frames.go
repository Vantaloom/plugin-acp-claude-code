package bridge

import (
	"encoding/json"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// The sub-agent's final report is not streamed as its own message: it comes back only as the Agent / Task tool's
// result, framed by the CLI (2.1.x): a `<tools-used-before-summary>` note, a "[Subagent hand-back] … The report
// follows:" preamble, the report with every line indented by two spaces, then `agentId: …` and `<usage>…</usage>` at
// column zero. claudeSubagentReport takes the report out so the mirror can end with it as the sub-agent's reply.
func claudeSubagentReport(result string) string {
	text := strings.ReplaceAll(result, "\r\n", "\n")
	const marker = "The report follows:"
	if i := strings.Index(text, marker); i >= 0 {
		text = text[i+len(marker):]
		text = strings.TrimPrefix(text, "\n")
	} else {
		return ""
	}
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "agentId:") || strings.HasPrefix(line, "<usage>") {
			break
		}
		lines = append(lines, strings.TrimPrefix(line, "  "))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func isClaudeSubagentTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "agent", "task":
		return true
	}
	return false
}

// subagentLaunched: the dispatching call returned at once and the sub-agent works on in the background; its end comes
// as a task_notification.
func subagentLaunched(structured json.RawMessage) bool {
	var r struct {
		IsAsync bool   `json:"isAsync"`
		Status  string `json:"status"`
	}
	return json.Unmarshal(structured, &r) == nil && (r.IsAsync || r.Status == "async_launched")
}

// onSubagentResult: the dispatching call returned. Unless the sub-agent works on, this is its end.
func (b *Bridge) onSubagentResult(s *claudeSession, toolUseID, result string, structured json.RawMessage, failed bool) {
	if !failed && subagentLaunched(structured) {
		return
	}
	how := "failed"
	if !failed {
		how = "completed"
		b.emitSubagentReport(s, toolUseID, result)
	}
	b.emitSubagentEnds(s, map[string]string{toolUseID: how})
}

// endLostTasks: the CLI process is gone, and its sub-agents and background commands with it.
func (b *Bridge) endLostTasks(s *claudeSession) {
	s.mu.Lock()
	ends := map[string]string{}
	for id := range s.runningSubagents {
		ends[id] = "killed"
	}
	s.mu.Unlock()
	b.emitSubagentEnds(s, ends)
	for _, t := range s.taskList() {
		if t.Running {
			s.noteTaskEnded(t.ID, "stopped")
		}
	}
}

// emitSubagentReport puts the sub-agent's report at the end of its mirror.
func (b *Bridge) emitSubagentReport(s *claudeSession, toolUseID, result string) {
	report := claudeSubagentReport(result)
	s.mu.Lock()
	said := strings.TrimSpace(s.runningSubagents[toolUseID])
	s.mu.Unlock()
	if report == "" || report == said {
		return // a CLI that forwards the sub-agent's words has already sent it
	}
	b.emitUpdate(s.id, map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       acp.TextBlock(report),
		"_meta":         map[string]any{acp.MetaParentToolCallID: toolUseID},
	})
}

// Sub-agents (Claude Code's Agent / Task tool) run inside the CLI: their messages arrive as stream-json frames whose
// `parent_tool_use_id` is the dispatching tool_use. They are forwarded tagged with acp.MetaParentToolCallID, so the
// host mirrors them into the sub-agent's own read-only conversation instead of the caller's flow, and they never
// touch the main turn's text / thinking / usage bookkeeping. A sub-agent's partial `stream_event`s are dropped: its
// complete assistant message follows. The CLI offers no way to message a running sub-agent.

type claudeSubagentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

func (b *Bridge) handleSubagentFrame(s *claudeSession, frameType, parentToolUseID string, rawLine []byte) {
	var env struct {
		Message struct {
			Usage   *claudeUsage          `json:"usage"`
			Content []claudeSubagentBlock `json:"content"`
		} `json:"message"`
	}
	switch frameType {
	case "assistant", "user":
	default:
		return
	}
	// The sub-agent's prompt (a user message whose content is a plain string) does not decode here: the host
	// already shows it as the mirror's first message.
	if json.Unmarshal(rawLine, &env) != nil {
		return
	}
	meta := func(toolName string) map[string]any {
		m := map[string]any{acp.MetaParentToolCallID: parentToolUseID}
		if toolName != "" {
			m["toolName"] = toolName
		}
		return m
	}
	s.mu.Lock()
	if s.runningSubagents == nil {
		s.runningSubagents = map[string]string{}
	}
	said := s.runningSubagents[parentToolUseID]
	for _, blk := range env.Message.Content {
		if frameType == "assistant" && blk.Type == "text" && blk.Text != "" {
			said = blk.Text
		}
	}
	s.runningSubagents[parentToolUseID] = said
	s.mu.Unlock()
	if u := env.Message.Usage; u != nil {
		if used := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens + u.OutputTokens; used > 0 {
			b.emitUpdate(s.id, map[string]any{"sessionUpdate": "usage_update", "used": used, "_meta": meta("")})
		}
	}
	for _, blk := range env.Message.Content {
		switch blk.Type {
		case "thinking":
			if blk.Thinking != "" {
				b.emitUpdate(s.id, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": acp.TextBlock(blk.Thinking), "_meta": meta("")})
			}
		case "text":
			if frameType == "assistant" && blk.Text != "" {
				b.emitUpdate(s.id, map[string]any{"sessionUpdate": "agent_message_chunk", "content": acp.TextBlock(blk.Text), "_meta": meta("")})
			}
		case "tool_use":
			if blk.ID == "" {
				continue
			}
			s.mu.Lock()
			if s.subagentTools == nil {
				s.subagentTools = make(map[string]string)
			}
			s.subagentTools[blk.ID] = blk.Name
			s.mu.Unlock()
			var input any
			_ = json.Unmarshal(blk.Input, &input)
			b.emitUpdate(s.id, map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    blk.ID,
				"title":         blk.Name,
				"kind":          classifyClaudeToolACPKind(blk.Name),
				"status":        "in_progress",
				"rawInput":      input,
				"_meta":         meta(blk.Name),
			})
		case "tool_result":
			if blk.ToolUseID == "" {
				continue
			}
			s.mu.Lock()
			name := s.subagentTools[blk.ToolUseID]
			delete(s.subagentTools, blk.ToolUseID)
			s.mu.Unlock()
			status := "completed"
			if blk.IsError {
				status = "failed"
			}
			b.emitUpdate(s.id, map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    blk.ToolUseID,
				"status":        status,
				"rawOutput":     decodeClaudeToolResultContent(blk.Content),
				"_meta":         meta(name),
			})
		}
	}
}
