package bridge

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// Claude Code's own background commands (G7): Bash / PowerShell with run_in_background, Monitor… run inside the CLI.
// stream-json (2.1.341, checked 2026-12-11 against a fake model — also while the session is idle) reports each as
// system/task_started (task_id, tool_use_id, task_type, description), system/task_updated (patch.status completed |
// failed | killed) and system/task_notification (status completed | failed | stopped) when it ends, and
// system/background_tasks_changed with the tasks still running; control_request stop_task stops one (killed /
// stopped come at once). The command line itself is only in the dispatching tool_use's input, so the bridge remembers
// those. It keeps the tasks per session for `_vantaloom/tasks/list` and turns `_vantaloom/tasks/stop` into stop_task.
// Sub-agent tasks (local_agent…) are not commands: they have their mirrors.

type claudeTask struct {
	info acp.AgentTaskInfo
	seq  uint64 // start order (several can start within one millisecond)
	// background: the task runs in the background. A foreground command that runs a while is a task too
	// (is_backgrounded false, so it could be sent to the background); it is not listed unless it goes there.
	background bool
	// cliSession: the CLI's own session id (its task output files live under it, task_output.go).
	cliSession string
	// toolUseID / toolName: the tool call that started it (a foreground command's live output goes to that row).
	toolUseID, toolName string
	// outputFile: the output file task_notification named (task_output.go finds it before that).
	outputFile string
	// liveDone: the tool call's result came; a foreground command's live output stops (task_output.go).
	liveDone bool
}

var taskSeq atomic.Uint64

// isCommandTask: the task types that are commands (Bash in the background, a command run by the CLI, monitors).
func isCommandTask(taskType string) bool {
	t := strings.ToLower(strings.TrimSpace(taskType))
	return t == "local_bash" || t == "local_command" || strings.HasPrefix(t, "monitor")
}

// noteToolCommand remembers the command line of a tool call (until its task starts, if it is one).
func (s *claudeSession) noteToolCommand(toolUseID string, input json.RawMessage) {
	var in struct {
		Command string `json:"command"`
	}
	if strings.TrimSpace(toolUseID) == "" || json.Unmarshal(input, &in) != nil || strings.TrimSpace(in.Command) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.toolCommands == nil {
		s.toolCommands = map[string]string{}
	}
	if len(s.toolCommands) >= maxRememberedCommands {
		clear(s.toolCommands) // calls that never became tasks
	}
	s.toolCommands[toolUseID] = strings.TrimSpace(in.Command)
}

const maxRememberedCommands = 256

// noteTaskStarted records a background command the CLI started; foreground: it is a foreground command whose output
// the tool call's row follows (task_output.go).
func (s *claudeSession) noteTaskStarted(raw []byte) (taskID string, foreground bool) {
	var f struct {
		TaskID      string `json:"task_id"`
		ToolUseID   string `json:"tool_use_id"`
		TaskType    string `json:"task_type"`
		Description string `json:"description"`
		SessionID   string `json:"session_id"`
		// Absent for task types that have no foreground (monitors…).
		IsBackgrounded *bool `json:"is_backgrounded"`
	}
	if json.Unmarshal(raw, &f) != nil || strings.TrimSpace(f.TaskID) == "" || !isCommandTask(f.TaskType) {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tasks == nil {
		s.tasks = map[string]*claudeTask{}
	}
	info := acp.AgentTaskInfo{
		ID: f.TaskID, Command: s.toolCommands[f.ToolUseID], Purpose: strings.TrimSpace(f.Description), Kind: f.TaskType,
		Running: true, StartedAtUnixMs: time.Now().UnixMilli(), HasOutput: true,
	}
	delete(s.toolCommands, f.ToolUseID)
	if info.Command == "" { // no command line (a monitor…): its description is what it is
		info.Command, info.Purpose = info.Purpose, ""
	}
	t := &claudeTask{
		info: info, seq: taskSeq.Add(1), background: f.IsBackgrounded == nil || *f.IsBackgrounded,
		cliSession: strings.TrimSpace(f.SessionID), toolUseID: strings.TrimSpace(f.ToolUseID),
	}
	if s.activeTurn != nil {
		t.toolName = s.activeTurn.seenTools[t.toolUseID]
	}
	s.tasks[f.TaskID] = t
	return f.TaskID, !t.background && t.toolUseID != ""
}

// noteTaskUpdated: system/task_updated — a status change in its patch ends the task.
func (s *claudeSession) noteTaskUpdated(raw []byte) {
	var f struct {
		TaskID string `json:"task_id"`
		Patch  struct {
			Status string `json:"status"`
		} `json:"patch"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return
	}
	switch st := strings.ToLower(strings.TrimSpace(f.Patch.Status)); st {
	case "completed", "failed":
		s.noteTaskEnded(f.TaskID, st)
	case "killed", "stopped", "cancelled":
		s.noteTaskEnded(f.TaskID, "stopped")
	}
}

// noteRunningTasks: system/background_tasks_changed lists the tasks still running; a recorded one missing from it
// has ended (its own end frame normally came first and said how).
func (s *claudeSession) noteRunningTasks(raw []byte) {
	var f struct {
		Tasks []struct {
			TaskID string `json:"task_id"`
		} `json:"tasks"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return
	}
	running := map[string]bool{}
	for _, t := range f.Tasks {
		running[t.TaskID] = true
	}
	s.mu.Lock()
	var gone []string
	for id, t := range s.tasks {
		if running[id] {
			t.background = true // listed here = in the background (a foreground command sent there too)
		} else if t.info.Running && t.background {
			gone = append(gone, id)
		}
	}
	s.mu.Unlock()
	for _, id := range gone {
		s.noteTaskEnded(id, "")
	}
}

// noteTaskEnded marks a recorded background command ended (other tasks are not recorded: nothing to do).
func (s *claudeSession) noteTaskEnded(taskID, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tasks[strings.TrimSpace(taskID)]
	if t == nil || !t.info.Running {
		return
	}
	t.info.Running = false
	t.info.Status = strings.TrimSpace(status)
	t.info.EndedAtUnixMs = time.Now().UnixMilli()
	// Ended ones are kept only for a while: the latest maxEndedTasks.
	var ended []*claudeTask
	for _, e := range s.tasks {
		if !e.info.Running {
			ended = append(ended, e)
		}
	}
	if len(ended) > maxEndedTasks {
		slices.SortFunc(ended, func(a, b *claudeTask) int {
			return cmp.Or(cmp.Compare(a.info.EndedAtUnixMs, b.info.EndedAtUnixMs), cmp.Compare(a.seq, b.seq))
		})
		for _, e := range ended[:len(ended)-maxEndedTasks] {
			delete(s.tasks, e.info.ID)
		}
	}
}

const maxEndedTasks = 32

func (s *claudeSession) taskList() []acp.AgentTaskInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := make([]*claudeTask, 0, len(s.tasks))
	for _, t := range s.tasks {
		if t.background {
			all = append(all, t)
		}
	}
	slices.SortFunc(all, func(a, b *claudeTask) int { return cmp.Compare(a.seq, b.seq) })
	out := make([]acp.AgentTaskInfo, 0, len(all))
	for _, t := range all {
		out = append(out, t.info)
	}
	return out
}

func (b *Bridge) registerTaskHandlers() {
	b.acpPeer.Handle(acp.MethodVantaloomTasksList, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.AgentTasksListParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		s := b.getSession(p.SessionID)
		if s == nil {
			return acp.AgentTasksListResult{}, nil
		}
		return acp.AgentTasksListResult{Tasks: s.taskList()}, nil
	})
	b.acpPeer.Handle(acp.MethodVantaloomTasksOutput, b.readTaskOutput)
	b.acpPeer.Handle(acp.MethodVantaloomTasksStop, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.AgentTasksStopParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		s := b.getSession(p.SessionID)
		if s == nil {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + p.SessionID}
		}
		if _, err := b.sendControlRequest(ctx, s, "stop_task", map[string]any{"subtype": "stop_task", "task_id": p.TaskID}, 10*time.Second); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "stop_task: " + err.Error()}
		}
		return acp.AgentTasksStopResult{Stopped: true}, nil
	})
}
