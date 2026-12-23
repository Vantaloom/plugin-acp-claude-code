package bridge

import (
	"encoding/json"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// A background sub-agent (Agent with run_in_background) keeps running after its dispatching call returned
// ("async_launched") and after the caller's turn ended. Claude Code reports its end on stream-json as a
// system/task_notification frame (tool_use_id = the dispatching tool_use, status = completed | failed | stopped; seen
// in the browser: no user frame carries it), and to the model as a <task-notification> in a user message
// (<tool-use-id>, <status>), which the bridge also reads when it is echoed. Either ends the sub-agent's mirror.

// taskNotificationEnds reads every <task-notification> in a user message's content (a plain string or text blocks)
// and returns tool-use-id → status.
func taskNotificationEnds(content json.RawMessage) map[string]string {
	var texts []string
	var str string
	if json.Unmarshal(content, &str) == nil {
		texts = append(texts, str)
	} else {
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(content, &blocks) != nil {
			return nil
		}
		for _, b := range blocks {
			if b.Type == "text" {
				texts = append(texts, b.Text)
			}
		}
	}
	out := map[string]string{}
	for _, text := range texts {
		rest := text
		for {
			i := strings.Index(rest, "<task-notification>")
			if i < 0 {
				break
			}
			rest = rest[i+len("<task-notification>"):]
			end := strings.Index(rest, "</task-notification>")
			body := rest
			if end >= 0 {
				body = rest[:end]
			}
			id := xmlField(body, "tool-use-id")
			if id != "" {
				status := xmlField(body, "status")
				if status == "" {
					status = "completed"
				}
				out[id] = status
			}
			if end < 0 {
				break
			}
			rest = rest[end:]
		}
	}
	return out
}

func xmlField(body, tag string) string {
	open, closing := "<"+tag+">", "</"+tag+">"
	i := strings.Index(body, open)
	if i < 0 {
		return ""
	}
	body = body[i+len(open):]
	j := strings.Index(body, closing)
	if j < 0 {
		return ""
	}
	return strings.TrimSpace(body[:j])
}

// onTaskNotification: a task ended. While the dispatching call itself is still open, its result follows, with the
// sub-agent's last words: that is the end then (subagent_frames.go).
func (b *Bridge) onTaskNotification(s *claudeSession, toolUseID, status string) {
	s.mu.Lock()
	ts := s.activeTurn
	resultFollows := false
	if ts != nil && !ts.finishedTools[toolUseID] {
		_, resultFollows = ts.seenTools[toolUseID]
	}
	s.mu.Unlock()
	if !resultFollows {
		b.emitSubagentEnds(s, map[string]string{toolUseID: status})
	}
}

// emitSubagentEnds tells the host the sub-agents of these dispatching calls ended.
func (b *Bridge) emitSubagentEnds(s *claudeSession, ends map[string]string) {
	for toolUseID, status := range ends {
		s.mu.Lock()
		delete(s.runningSubagents, toolUseID)
		s.mu.Unlock()
		b.emitUpdate(s.id, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"_meta":         map[string]any{acp.MetaParentToolCallID: toolUseID, acp.MetaSubagentEnded: status},
		})
	}
}
