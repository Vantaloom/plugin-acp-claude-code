package bridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/proc"
)

// L75 danger reflection for Claude Code (gateway / direct tracks; the official subscription's auto mode is Claude's
// own). While a tool call waits — a native one for its can_use_tool answer, a Vantaloom one for its MCP result, which
// the host holds back while it decides — the host asks the agent to re-think it. The bridge runs
// the same CLI with the same flags as the session's, plus `--resume <session> --fork-session --session-id <new id>`:
// Claude Code's own "branch off a copy" of a session — the original session file is only read. The copy gets the
// question as one more user message (the 「裁决」 tool described at its end; the tool list is the session's, byte for
// byte). An SDK PreToolUse hook and can_use_tool deny every tool, so nothing runs; the first complete model response is
// the answer, then the process is killed and the copy's files are deleted — on success, failure, timeout and stop.

const (
	reflectHookCallback     = "vtl_reflect_block"
	reflectToolDeniedReason = "Vantaloom danger reflection: no tool runs in this copy of the session."
	defaultForkReflectWait  = 90 * time.Second
)

// newClaudeSessionUUID is a random (v4) UUID, the form Claude Code takes for --session-id.
func newClaudeSessionUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// claudeConfigDirFrom is the config directory the CLI uses with this environment: CLAUDE_CONFIG_DIR when set (every
// gateway / direct launch sets it to the conversation's own folder), else ~/.claude.
func claudeConfigDirFrom(env []string, home string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && strings.EqualFold(strings.TrimSpace(k), "CLAUDE_CONFIG_DIR") && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return filepath.Join(home, ".claude")
}

// removeForkArtifacts deletes what the CLI wrote for one forked session: every entry under the config directory, up
// to three levels deep, whose name starts with the fork's id (projects/<folder>/<id>.jsonl and projects/<folder>/<id>/,
// todos/<id>-…, file-history/<id>/, session-env/<id>/). The id is a fresh random UUID, so nothing else matches — the
// original session's files keep their own id and are never touched.
func removeForkArtifacts(cfgDir, forkID string) error {
	forkID = strings.TrimSpace(forkID)
	if len(forkID) < 32 || strings.TrimSpace(cfgDir) == "" {
		return fmt.Errorf("refusing to clean %q for fork id %q", cfgDir, forkID)
	}
	root := filepath.Clean(cfgDir)
	var victims []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if path == root {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		depth := len(strings.Split(rel, string(filepath.Separator)))
		if strings.HasPrefix(d.Name(), forkID) {
			victims = append(victims, path)
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() && depth >= 3 {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, v := range victims {
		if err := os.RemoveAll(v); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// callIsOpenLocked: the model has made this call and its result has not come back (a sub-agent's call included).
func (s *claudeSession) callIsOpenLocked(id string) bool {
	if s.waitingPermission[id] {
		return true
	}
	if _, ok := s.subagentTools[id]; ok {
		return true
	}
	if s.activeTurn == nil || s.activeTurn.finishedTools[id] {
		return false
	}
	_, made := s.activeTurn.seenTools[id]
	return made
}

// awaitOpenCall reports whether the call can be reflected on ("": the end of a turn, no call). The CLI sends a
// Vantaloom call to the host and its own report of it to us at the same moment, so the report may still be on its way.
func (s *claudeSession) awaitOpenCall(ctx context.Context, id string) bool {
	const reportDelay = 2 * time.Second
	for deadline := time.Now().Add(reportDelay); ; {
		s.mu.Lock()
		ts := s.activeTurn
		open := s.callIsOpenLocked(id)
		over := ts == nil || ts.finishedTools[id]
		s.mu.Unlock()
		if id == "" {
			return ts == nil
		}
		if open || over || time.Now().After(deadline) || ctx.Err() != nil {
			return open
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// reflectInFork answers one `_vantaloom/danger_reflection/ask`.
func (b *Bridge) reflectInFork(ctx context.Context, s *claudeSession, p acp.DangerReflectionParams) acp.DangerReflectionResult {
	toolCallID := strings.TrimSpace(p.ToolCallID)
	ready := s.awaitOpenCall(ctx, toolCallID)
	s.mu.Lock()
	mainID := s.cliSessionID
	s.mu.Unlock()
	switch {
	case !b.keepsSessionFile():
		return acp.DangerReflectionResult{Unsupported: "官方订阅档的自动模式是 Claude Code 自己的"}
	case mainID == "":
		return acp.DangerReflectionResult{Unsupported: "这个 Claude Code 进程没有可以分叉的会话文件"}
	case !ready:
		if toolCallID == "" {
			return acp.DangerReflectionResult{Unsupported: "这个会话此刻仍在运行一轮，不能做轮末反思"}
		}
		return acp.DangerReflectionResult{Unsupported: "Claude Code 这一轮里没有这条还没做完的调用（" + toolCallID + "）"}
	}
	cmd, err := b.claudeCommand(s)
	if err != nil {
		return acp.DangerReflectionResult{Error: err.Error()}
	}
	home, _ := os.UserHomeDir()
	forkID := newClaudeSessionUUID()
	cfgDir := claudeConfigDirFrom(cmd.env, home)
	timeout := time.Duration(p.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = defaultForkReflectWait
	}
	args := append(cmd.args, "--resume", mainID, "--fork-session", "--session-id", forkID)
	res := runForkReflection(ctx, forkRun{
		spec:     proc.Spec{Path: cmd.bin, Args: args, Dir: cmd.dir, Env: cmd.env},
		question: p.Question,
		maxBytes: p.MaxOutputBytes,
		timeout:  timeout,
	})
	if err := removeForkArtifacts(cfgDir, forkID); err != nil {
		fmt.Fprintf(os.Stderr, "[claude-code] delete the reflection copy %s: %v\n", forkID, err)
	}
	return res
}

// forkRun is one reflection process: the CLI to start, the question, the reply cap and the time it may take.
type forkRun struct {
	spec     proc.Spec
	question string
	maxBytes int
	timeout  time.Duration
}

// runForkReflection starts the forked CLI, asks, reads the first complete response and kills the process.
func runForkReflection(ctx context.Context, run forkRun) acp.DangerReflectionResult {
	rctx, cancel := context.WithTimeout(ctx, run.timeout)
	defer cancel()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	stderr := &forkStderr{}
	spec := run.spec
	spec.Stdin, spec.Stdout, spec.Stderr = inR, outW, stderr
	mp, err := proc.Start(rctx, spec)
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return acp.DangerReflectionResult{Error: "start the forked Claude Code: " + err.Error()}
	}
	go func() {
		_ = mp.Wait()
		_ = outW.Close()
		_ = inR.Close()
	}()
	defer func() {
		_ = inW.Close()
		_ = mp.KillTree()
		<-mp.Done()
		_ = outR.Close()
	}()

	var wmu sync.Mutex
	write := func(v any) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		wmu.Lock()
		defer wmu.Unlock()
		_, err = inW.Write(append(raw, '\n'))
		return err
	}
	replies := make(chan forkReply, 1)
	go func() { replies <- readForkReply(outR, write, run.maxBytes) }()
	// The pipe blocks until the CLI reads: write from a goroutine so a CLI that never reads still times out here.
	go func() {
		_ = write(map[string]any{"type": "control_request", "request_id": "vtl_reflect_init", "request": map[string]any{
			"subtype": "initialize",
			"hooks":   map[string]any{"PreToolUse": []map[string]any{{"hookCallbackIds": []string{reflectHookCallback}}}},
		}})
		_ = write(map[string]any{
			"type":               "user",
			"message":            map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": run.question}}},
			"session_id":         "default",
			"parent_tool_use_id": nil,
		})
	}()

	select {
	case r := <-replies:
		out := r.result()
		if out.Error == "" && !r.complete {
			out.Error = firstNonEmptyText(stderr.tail(), "the forked Claude Code ended without a response")
		}
		return out
	case <-rctx.Done():
		if ctx.Err() != nil {
			return acp.DangerReflectionResult{Error: "运行被停止"}
		}
		return acp.DangerReflectionResult{Error: fmt.Sprintf("反思超时（%d 秒）", int(run.timeout.Seconds()))}
	}
}

// forkReply is the first model response of the forked session.
type forkReply struct {
	text      strings.Builder
	toolCalls []acp.DangerReflectionToolCall
	usage     acp.TokenUsage
	err       string
	complete  bool
}

func (r *forkReply) result() acp.DangerReflectionResult {
	out := acp.DangerReflectionResult{Text: r.text.String(), ToolCalls: r.toolCalls, Error: r.err}
	if r.usage != (acp.TokenUsage{}) {
		u := r.usage
		u.TotalTokens = u.InputTokens + u.OutputTokens + u.CachedReadTokens + u.CachedWriteTokens
		out.Usage = &u
	}
	return out
}

// readForkReply reads the fork's stream-json until its first response is complete (message_stop), the reply reaches
// the cap, a result frame ends the turn, or the stream ends. It answers the CLI's control requests on the way: every
// PreToolUse hook and every can_use_tool is a denial.
func readForkReply(r io.Reader, write func(any) error, maxBytes int) forkReply {
	if maxBytes <= 0 {
		maxBytes = 16 * 1024
	}
	var out forkReply
	type toolBlock struct {
		name string
		args strings.Builder
	}
	blocks := map[int]*toolBlock{}
	var order []int
	sawStream := false
	var fallbackText strings.Builder
	var fallbackCalls []acp.DangerReflectionToolCall
	finish := func() {
		for _, i := range order {
			blk := blocks[i]
			args := strings.TrimSpace(blk.args.String())
			if args == "" {
				args = "{}"
			}
			out.toolCalls = append(out.toolCalls, acp.DangerReflectionToolCall{Name: blk.name, Arguments: args})
		}
		if !sawStream {
			out.text.WriteString(fallbackText.String())
			out.toolCalls = append(out.toolCalls, fallbackCalls...)
		}
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var f struct {
			Type            string          `json:"type"`
			Subtype         string          `json:"subtype"`
			IsError         bool            `json:"is_error"`
			Result          string          `json:"result"`
			ParentToolUseID string          `json:"parent_tool_use_id"`
			RequestID       string          `json:"request_id"`
			Request         json.RawMessage `json:"request"`
			ErrorStatus     *int            `json:"error_status"`
			Error           json.RawMessage `json:"error"`
			Event           struct {
				Type    string `json:"type"`
				Index   int    `json:"index"`
				Message struct {
					Usage *claudeUsage `json:"usage"`
				} `json:"message"`
				ContentBlock struct {
					Type string `json:"type"`
					Name string `json:"name"`
				} `json:"content_block"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					PartialJSON string `json:"partial_json"`
				} `json:"delta"`
				Usage *claudeUsage `json:"usage"`
			} `json:"event"`
			Message struct {
				Content []struct {
					Type  string          `json:"type"`
					Text  string          `json:"text"`
					Name  string          `json:"name"`
					Input json.RawMessage `json:"input"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &f) != nil || f.ParentToolUseID != "" {
			continue
		}
		switch f.Type {
		case "control_request":
			_ = write(forkControlAnswer(f.RequestID, f.Request))
		case "stream_event":
			sawStream = true
			switch f.Event.Type {
			case "message_start":
				if u := f.Event.Message.Usage; u != nil {
					out.usage.InputTokens += u.InputTokens
					out.usage.CachedReadTokens += u.CacheReadInputTokens
					out.usage.CachedWriteTokens += u.CacheCreationInputTokens
					out.usage.OutputTokens += u.OutputTokens
				}
			case "content_block_start":
				if f.Event.ContentBlock.Type == "tool_use" {
					blocks[f.Event.Index] = &toolBlock{name: f.Event.ContentBlock.Name}
					order = append(order, f.Event.Index)
				}
			case "content_block_delta":
				switch f.Event.Delta.Type {
				case "text_delta":
					out.text.WriteString(f.Event.Delta.Text)
					if out.text.Len() >= maxBytes {
						out.complete = true
						finish()
						return out
					}
				case "input_json_delta":
					if blk := blocks[f.Event.Index]; blk != nil {
						blk.args.WriteString(f.Event.Delta.PartialJSON)
					}
				}
			case "message_delta":
				if u := f.Event.Usage; u != nil && u.OutputTokens > out.usage.OutputTokens {
					out.usage.OutputTokens = u.OutputTokens
				}
			case "message_stop":
				out.complete = true
				finish()
				return out
			}
		case "assistant":
			for _, c := range f.Message.Content {
				switch c.Type {
				case "text":
					fallbackText.WriteString(c.Text)
				case "tool_use":
					args := strings.TrimSpace(string(c.Input))
					if args == "" {
						args = "{}"
					}
					fallbackCalls = append(fallbackCalls, acp.DangerReflectionToolCall{Name: c.Name, Arguments: args})
				}
			}
		case "system":
			if f.Subtype == "api_retry" && f.ErrorStatus != nil && isHardAPIStatus(*f.ErrorStatus) {
				out.err = fmt.Sprintf("HTTP %d: %s", *f.ErrorStatus, firstNonEmptyText(parseControlErrorString(f.Error), "API request failed"))
				finish()
				return out
			}
		case "result":
			if f.IsError || strings.HasPrefix(f.Subtype, "error") {
				out.err = firstNonEmptyText(strings.TrimSpace(f.Result), "the forked Claude Code failed ("+f.Subtype+")")
			} else {
				out.complete = true
			}
			finish()
			return out
		}
	}
	finish()
	return out
}

type claudeUsage struct {
	InputTokens              uint64 `json:"input_tokens"`
	OutputTokens             uint64 `json:"output_tokens"`
	CacheReadInputTokens     uint64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens uint64 `json:"cache_creation_input_tokens"`
}

// forkControlAnswer: in the reflection copy every tool is refused, by the PreToolUse hook and by can_use_tool.
func forkControlAnswer(requestID string, raw json.RawMessage) map[string]any {
	var req struct {
		Subtype string `json:"subtype"`
	}
	_ = json.Unmarshal(raw, &req)
	var response map[string]any
	switch req.Subtype {
	case "hook_callback":
		response = map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": reflectToolDeniedReason,
		}}
	case "can_use_tool":
		response = map[string]any{"behavior": "deny", "message": reflectToolDeniedReason, "interrupt": true}
	default:
		response = map[string]any{}
	}
	return map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": requestID, "response": response}}
}

func isHardAPIStatus(status int) bool {
	switch status {
	case 400, 401, 403, 404, 422, 424:
		return true
	}
	return false
}

func firstNonEmptyText(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// forkStderr keeps the end of the forked CLI's stderr for the error message.
type forkStderr struct {
	mu  sync.Mutex
	buf []byte
}

func (w *forkStderr) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.buf = append(w.buf, p...)
	if len(w.buf) > 8<<10 {
		w.buf = append([]byte(nil), w.buf[len(w.buf)-8<<10:]...)
	}
	w.mu.Unlock()
	return len(p), nil
}

func (w *forkStderr) tail() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.TrimSpace(string(w.buf))
}
