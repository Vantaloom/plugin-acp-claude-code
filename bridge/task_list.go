package bridge

import (
	"encoding/json"
	"regexp"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// Claude Code's task tools (TaskCreate / TaskUpdate / TaskGet / TaskList — TodoWrite's successor in some versions): each
// call is a plan row, but none carries the whole list, so a row alone showed one orphan step (L81). The bridge keeps the
// session's list from the calls and their results and, after each task call, publishes the whole list as an ACP plan; the
// workbench folds a published plan into the call row before it (plan-folding.ts), so the row shows the list as it is.

type planTask struct {
	id, subject, status string
}

func isClaudeTaskTool(name string) bool {
	switch name {
	case "TaskCreate", "TaskUpdate", "TaskGet", "TaskList":
		return true
	}
	return false
}

// noteTaskInput keeps a task call's input until its result (the result does not repeat it).
func (s *claudeSession) noteTaskInput(toolUseID, name string, input json.RawMessage) {
	if !isClaudeTaskTool(name) || toolUseID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taskInputs == nil {
		s.taskInputs = map[string]json.RawMessage{}
	}
	s.taskInputs[toolUseID] = input
}

var taskCreatedIDRe = regexp.MustCompile(`#(\w+)`)

// planTaskStatus maps a task status onto the plan's three.
func planTaskStatus(st string) string {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "in_progress", "inprogress", "active":
		return "in_progress"
	case "completed", "done":
		return "completed"
	}
	return "pending"
}

// onTaskResult updates the session's task list from a task call's result and publishes it.
func (b *Bridge) onTaskResult(s *claudeSession, toolUseID, name string, structured json.RawMessage, text string, isErr bool) {
	if !isClaudeTaskTool(name) {
		return
	}
	s.mu.Lock()
	raw := s.taskInputs[toolUseID]
	delete(s.taskInputs, toolUseID)
	if isErr {
		s.mu.Unlock()
		return
	}
	var in struct {
		TaskID  string `json:"taskId"`
		Subject string `json:"subject"`
		Status  string `json:"status"`
	}
	_ = json.Unmarshal(raw, &in)
	var res struct {
		Task *struct {
			ID      json.RawMessage `json:"id"`
			Subject string          `json:"subject"`
		} `json:"task"`
		Tasks []struct {
			ID      json.RawMessage `json:"id"`
			Subject string          `json:"subject"`
			Status  string          `json:"status"`
		} `json:"tasks"`
	}
	_ = json.Unmarshal(structured, &res)
	switch name {
	case "TaskCreate":
		id := ""
		subject := strings.TrimSpace(in.Subject)
		if res.Task != nil {
			id = taskIDOf(res.Task.ID)
			if strings.TrimSpace(res.Task.Subject) != "" {
				subject = strings.TrimSpace(res.Task.Subject)
			}
		}
		if id == "" {
			if m := taskCreatedIDRe.FindStringSubmatch(text); m != nil {
				id = m[1]
			}
		}
		if subject != "" {
			s.planTasks = append(s.planTasks, planTask{id: id, subject: subject, status: "pending"})
		}
	case "TaskUpdate":
		id := strings.TrimPrefix(strings.TrimSpace(in.TaskID), "#")
		for i := range s.planTasks {
			if s.planTasks[i].id != id || id == "" {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(in.Status), "deleted") {
				s.planTasks = append(s.planTasks[:i], s.planTasks[i+1:]...)
				break
			}
			if in.Status != "" {
				s.planTasks[i].status = planTaskStatus(in.Status)
			}
			if strings.TrimSpace(in.Subject) != "" {
				s.planTasks[i].subject = strings.TrimSpace(in.Subject)
			}
			break
		}
	case "TaskList":
		if res.Tasks != nil {
			s.planTasks = s.planTasks[:0]
			for _, t := range res.Tasks {
				if strings.TrimSpace(t.Subject) != "" {
					s.planTasks = append(s.planTasks, planTask{id: taskIDOf(t.ID), subject: strings.TrimSpace(t.Subject), status: planTaskStatus(t.Status)})
				}
			}
		}
	}
	entries := make([]acp.PlanEntry, 0, len(s.planTasks))
	for _, t := range s.planTasks {
		entries = append(entries, acp.PlanEntry{Content: t.subject, Status: planTaskStatus(t.status)})
	}
	s.mu.Unlock()
	if len(entries) == 0 && name != "TaskUpdate" && name != "TaskList" {
		return // no list known yet: nothing to publish
	}
	b.emitUpdate(s.id, map[string]any{"sessionUpdate": "plan", "entries": entries})
}

// taskIDOf is a task id as text, whether the CLI wrote it as a number or a string.
func taskIDOf(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(string(raw))
}
