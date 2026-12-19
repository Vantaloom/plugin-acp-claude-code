package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/fsutil"
)

// A command's output (H8). Claude Code runs Bash / PowerShell in "file mode": stdout and stderr go straight into
// <CLAUDE_CODE_TMPDIR or the system temp dir>/<claude | claude-<uid>>/<project>/<CLI session>/tasks/<task>.output
// (src/utils/task/diskOutput.ts) — for a background command and for a foreground one that runs a while alike. The
// bridge reads its end for `_vantaloom/tasks/output` (the background-commands panel's tab), and while a foreground
// command runs it puts the output into that tool call's row once a second, as Codex's streamed output does.

const foregroundOutputPoll = time.Second

// foregroundOutputTail is how much of a running foreground command's output its row shows.
const foregroundOutputTail = 32 << 10

func (s *claudeSession) noteTaskOutputFile(taskID, path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.tasks[strings.TrimSpace(taskID)]; t != nil {
		t.outputFile = strings.TrimSpace(path)
	}
}

// endLiveOutput: the tool call's result came — its command's live output stops (under liveMu, so a poll that is
// emitting finishes first and none comes after the result).
func (s *claudeSession) endLiveOutput(toolUseID string) {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tasks {
		if t.toolUseID == toolUseID {
			t.liveDone = true
		}
	}
}

// taskOutputPath is where a task's output is: the file the CLI named, else found under its temp dir.
func (s *claudeSession) taskOutputPath(taskID string) (string, error) {
	s.mu.Lock()
	t := s.tasks[strings.TrimSpace(taskID)]
	var named, cliSession string
	if t != nil {
		named, cliSession = t.outputFile, t.cliSession
	}
	s.mu.Unlock()
	if t == nil {
		return "", fmt.Errorf("没有这条后台命令：%s", taskID)
	}
	if named != "" {
		return named, nil
	}
	if cliSession == "" {
		return "", errors.New("Claude Code 没报这条命令所在的会话，找不到它的输出文件")
	}
	pattern := filepath.Join(claudeTempDir(), "*", cliSession, "tasks", taskID+".output")
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return "", fmt.Errorf("找不到这条命令的输出文件（%s）", pattern)
	}
	return matches[0], nil
}

// claudeTempDir is Claude Code's per-user temp dir (src/utils/permissions/filesystem.ts getClaudeTempDir):
// CLAUDE_CODE_TMPDIR overrides everywhere; otherwise macOS uses /tmp (resolving /private/tmp via EvalSymlinks) while
// Linux and Windows honor os.TempDir() ($TMPDIR on Linux/Termux/containers).
func claudeTempDir() string {
	return claudeTempDirFor(runtime.GOOS, os.Getenv("CLAUDE_CODE_TMPDIR"), os.TempDir(), os.Getuid(), filepath.EvalSymlinks)
}

func claudeTempDirFor(goos, claudeTmpEnv, sysTempDir string, uid int, evalSymlinks func(string) (string, error)) string {
	base := strings.TrimSpace(claudeTmpEnv)
	if base == "" {
		if goos == "darwin" {
			base = "/tmp"
		} else {
			base = strings.TrimSpace(sysTempDir)
			if base == "" {
				base = "/tmp"
			}
		}
	}
	if evalSymlinks != nil {
		if real, err := evalSymlinks(base); err == nil && strings.TrimSpace(real) != "" {
			base = real
		}
	}
	if goos == "windows" {
		cleanWin := strings.TrimRight(strings.ReplaceAll(base, "/", `\`), `\`)
		return cleanWin + `\claude`
	}
	return filepath.Join(base, fmt.Sprintf("claude-%d", uid))
}

func (b *Bridge) readTaskOutput(_ context.Context, raw json.RawMessage) (any, error) {
	var p acp.AgentTaskOutputParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
	}
	s := b.getSession(p.SessionID)
	if s == nil {
		return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + p.SessionID}
	}
	path, err := s.taskOutputPath(p.TaskID)
	if err != nil {
		return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: err.Error()}
	}
	tail := p.TailBytes
	if tail <= 0 {
		tail = acp.AgentTaskOutputDefaultTail
	}
	text, truncated, err := fsutil.ReadTail(path, tail)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "输出文件已经不在了：" + path}
		}
		return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: "读不了输出文件：" + err.Error()}
	}
	return acp.AgentTaskOutputResult{Text: text, Truncated: truncated}, nil
}

// followForegroundOutput puts a running foreground command's output into its tool call's row until the command
// ends, goes to the background (it is in the panel then) or its result comes.
func (b *Bridge) followForegroundOutput(s *claudeSession, taskID string) {
	var lastSize int64 = -1
	path := ""
	for {
		time.Sleep(foregroundOutputPoll)
		s.mu.Lock()
		t := s.tasks[taskID]
		live := t != nil && t.info.Running && !t.background && !t.liveDone
		var toolUseID, toolName string
		if live {
			toolUseID, toolName = t.toolUseID, t.toolName
		}
		s.mu.Unlock()
		if !live {
			return
		}
		if path == "" {
			path, _ = s.taskOutputPath(taskID) // not there yet: next second
			if path == "" {
				continue
			}
		}
		st, err := os.Stat(path)
		if err != nil || st.Size() == lastSize {
			continue
		}
		lastSize = st.Size()
		text, _, err := fsutil.ReadTail(path, foregroundOutputTail)
		if err != nil || text == "" {
			continue
		}
		b.emitLiveOutput(s, taskID, toolUseID, toolName, text)
	}
}

func (b *Bridge) emitLiveOutput(s *claudeSession, taskID, toolUseID, toolName, text string) {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	s.mu.Lock()
	t := s.tasks[taskID]
	live := t != nil && t.info.Running && !t.background && !t.liveDone
	s.mu.Unlock()
	if !live {
		return
	}
	meta := map[string]any{}
	if toolName != "" {
		meta["toolName"] = toolName
	}
	rawOut, _ := json.Marshal(text)
	b.emitUpdate(s.id, map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    toolUseID,
		"status":        "in_progress",
		"rawOutput":     json.RawMessage(rawOut),
		"content":       []acp.ToolCallContent{{Type: "content", Content: &acp.ContentBlock{Type: "text", Text: text}}},
		"_meta":         meta,
	})
}
