package bridge

// Tests against the real `claude` CLI: VTL_CLAUDE_E2E_BIN names it (they skip without it). The model behind it is a
// scripted Anthropic Messages server on the loopback; the CLI runs on a config directory of its own, and everything
// that is not the loopback goes to a proxy nobody listens on, so no account and no outside service is involved.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

const summaryMark = "SUMMARY-MARK-"

var summaryMarkRe = regexp.MustCompile(summaryMark + `(\d+)`)

type modelCall struct {
	name string
	args any
}

type modelReply struct {
	text  string
	calls []modelCall
	// status answers with this HTTP status; cut drops the connection after the first text; empty answers with no content.
	status int
	errMsg string
	cut    bool
	empty  bool
	// hold: the reply waits for this (a turn that is still thinking).
	hold chan struct{}
}

type modelRequest struct {
	tokens  int // size of the request, bytes / 4: also what the fake reports as input_tokens
	system  string
	texts   []string // the text of every message, in order
	tools   []string
	raw     string
	summary bool // the CLI asked for a compaction summary
}

func (r modelRequest) contains(s string) bool { return strings.Contains(r.raw, s) }

// newestSummary is the highest compaction summary the request carries (0: none).
func (r modelRequest) newestSummary() int {
	n := 0
	for _, m := range summaryMarkRe.FindAllStringSubmatch(r.raw, -1) {
		if v, _ := strconv.Atoi(m[1]); v > n {
			n = v
		}
	}
	return n
}

// scriptedModel answers the CLI. next decides an ordinary request; summaries are numbered.
type scriptedModel struct {
	t         *testing.T
	srv       *httptest.Server
	mu        sync.Mutex
	next      func(req modelRequest) modelReply
	requests  []modelRequest
	summaries int
}

func newScriptedModel(t *testing.T, next func(modelRequest) modelReply) *scriptedModel {
	m := &scriptedModel{t: t, next: next}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *scriptedModel) setNext(next func(modelRequest) modelReply) {
	m.mu.Lock()
	m.next = next
	m.mu.Unlock()
}

// main lists the requests that carry tools and are not summary requests: the agent's own steps.
func (m *scriptedModel) main() []modelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []modelRequest
	for _, r := range m.requests {
		if len(r.tools) > 0 && !r.summary {
			out = append(out, r)
		}
	}
	return out
}

func (m *scriptedModel) last() modelRequest {
	all := m.main()
	if len(all) == 0 {
		m.t.Fatal("the model was never asked")
	}
	return all[len(all)-1]
}

func (m *scriptedModel) summaryCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.summaries
}

func (m *scriptedModel) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	if r.Method != http.MethodPost || !strings.Contains(r.URL.Path, "/messages") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[],"has_more":false}`)
		return
	}
	var q struct {
		Model    string          `json:"model"`
		Stream   bool            `json:"stream"`
		System   json.RawMessage `json:"system"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &q); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req := modelRequest{tokens: len(raw) / 4, system: string(q.System), raw: string(raw)}
	for _, msg := range q.Messages {
		req.texts = append(req.texts, msg.Role+": "+string(msg.Content))
	}
	for _, tl := range q.Tools {
		req.tools = append(req.tools, tl.Name)
	}
	if strings.Contains(r.URL.Path, "count_tokens") {
		_ = json.NewEncoder(w).Encode(map[string]any{"input_tokens": req.tokens})
		return
	}
	lastText := ""
	if n := len(req.texts); n > 0 {
		lastText = req.texts[n-1]
	}
	req.summary = strings.Contains(lastText, "create a detailed summary of")

	m.mu.Lock()
	m.requests = append(m.requests, req)
	n := len(m.requests)
	var rep modelReply
	if req.summary {
		m.summaries++
		rep = modelReply{text: fmt.Sprintf("<analysis>draft</analysis>\n<summary>\n%s%d: steps so far are done, go on with the rest.\n</summary>", summaryMark, m.summaries)}
	} else if m.next != nil {
		rep = m.next(req)
	}
	m.mu.Unlock()

	if rep.hold != nil {
		select {
		case <-rep.hold:
		case <-r.Context().Done():
			return
		}
	}
	if rep.status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rep.status)
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": rep.errMsg}})
		return
	}
	out := len(rep.text)/4 + 1
	if !q.Stream {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": fmt.Sprintf("msg_%d", n), "type": "message", "role": "assistant", "model": q.Model, "stop_reason": "end_turn",
			"content": []any{map[string]any{"type": "text", "text": rep.text}},
			"usage":   map[string]any{"input_tokens": req.tokens, "output_tokens": out},
		})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(event string, data map[string]any) {
		data["type"] = event
		b, _ := json.Marshal(data)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}
	send("message_start", map[string]any{"message": map[string]any{
		"id": fmt.Sprintf("msg_%d", n), "type": "message", "role": "assistant", "model": q.Model, "content": []any{},
		"usage": map[string]any{"input_tokens": req.tokens, "output_tokens": 1},
	}})
	idx := 0
	block := func(start, delta map[string]any) {
		send("content_block_start", map[string]any{"index": idx, "content_block": start})
		send("content_block_delta", map[string]any{"index": idx, "delta": delta})
		if rep.cut {
			panic(http.ErrAbortHandler)
		}
		send("content_block_stop", map[string]any{"index": idx})
		idx++
	}
	if rep.text != "" {
		block(map[string]any{"type": "text", "text": ""}, map[string]any{"type": "text_delta", "text": rep.text})
	}
	for i, c := range rep.calls {
		args, _ := json.Marshal(c.args)
		block(map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%d_%d", n, i), "name": c.name, "input": map[string]any{}},
			map[string]any{"type": "input_json_delta", "partial_json": string(args)})
	}
	stop := "end_turn"
	if len(rep.calls) > 0 {
		stop = "tool_use"
	}
	send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop}, "usage": map[string]any{"output_tokens": out}})
	send("message_stop", map[string]any{})
}

// realCLI is one bridge driving the real CLI, with a host on the other end.
type realCLI struct {
	t      *testing.T
	b      *Bridge
	peer   *acp.Peer
	sid    string
	cwd    string
	cfgDir string

	mu      sync.Mutex
	updates []map[string]any
	// onPermission answers session/request_permission (nil: allow once).
	onPermission func(acp.RequestPermissionParams) string
}

func startRealCLI(t *testing.T, model *scriptedModel, tune func(*Options)) *realCLI {
	t.Helper()
	bin := strings.TrimSpace(os.Getenv("VTL_CLAUDE_E2E_BIN"))
	if bin == "" {
		t.Skip("VTL_CLAUDE_E2E_BIN is not set")
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		up := strings.ToUpper(k)
		if strings.HasPrefix(up, "ANTHROPIC") || strings.HasPrefix(up, "CLAUDE") || strings.HasSuffix(up, "_PROXY") {
			t.Setenv(k, "") // t.Setenv restores it afterwards
			_ = os.Unsetenv(k)
		}
	}
	cfgDir, cwd := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("DISABLE_AUTOUPDATER", "1")
	t.Setenv("CLAUDE_CODE_AUTO_COMPACT_WINDOW", "100000") // the smallest the CLI takes

	opts := Options{ClaudeExecutablePath: bin, GatewayBaseURL: model.srv.URL}
	if tune != nil {
		tune(&opts)
	}
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	h := &realCLI{t: t, cwd: cwd, cfgDir: cfgDir, b: New(c2sR, s2cW, opts), peer: acp.NewPeer(s2cR, c2sW)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		h.b.Close()
		cancel()
		_ = c2sW.Close()
		_ = s2cW.Close()
	})
	h.peer.OnNotify(acp.MethodSessionUpdate, func(_ context.Context, raw json.RawMessage) {
		var p struct {
			Update map[string]any `json:"update"`
		}
		if json.Unmarshal(raw, &p) == nil {
			h.mu.Lock()
			h.updates = append(h.updates, p.Update)
			h.mu.Unlock()
		}
	})
	h.peer.Handle(acp.MethodSessionRequestPermission, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.RequestPermissionParams
		_ = json.Unmarshal(raw, &p)
		h.mu.Lock()
		answer := h.onPermission
		h.mu.Unlock()
		choice := "allow_once"
		if answer != nil {
			choice = answer(p)
		}
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": choice}}, nil
	})
	go func() { _ = h.b.ServeACP(ctx) }()
	go func() { _ = h.peer.Serve(ctx) }()

	h.call(acp.MethodInitialize, acp.InitializeParams{ProtocolVersion: acp.V1ProtocolVersion()}, nil)
	h.newSession("unrestricted")
	return h
}

func (h *realCLI) newSession(mode string, folders ...string) {
	h.t.Helper()
	var res acp.SessionNewResult
	h.call(acp.MethodSessionNew, acp.SessionNewParams{
		Cwd: h.cwd, AdditionalDirectories: folders, Meta: map[string]any{"modelId": "fake-model", "modeId": mode},
	}, &res)
	h.sid = res.SessionID
}

func (h *realCLI) call(method string, params, out any) {
	h.t.Helper()
	if err := h.tryCall(method, params, out); err != nil {
		h.t.Fatalf("%s: %v", method, err)
	}
}

func (h *realCLI) tryCall(method string, params, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	return h.peer.Call(ctx, method, params, out)
}

func (h *realCLI) prompt(round, text string) (acp.SessionPromptResult, error) {
	var res acp.SessionPromptResult
	err := h.tryCall(acp.MethodSessionPrompt, acp.SessionPromptParams{
		SessionID: h.sid, Prompt: []acp.ContentBlock{acp.TextBlock(text)}, Meta: map[string]any{"roundId": round},
	}, &res)
	return res, err
}

func (h *realCLI) mustPrompt(round, text string) {
	h.t.Helper()
	if _, err := h.prompt(round, text); err != nil {
		h.t.Fatalf("round %s: %v", round, err)
	}
}

// rollback drops a round and what followed it, the way the host does for a retry.
func (h *realCLI) rollback(round string, remaining int) bool {
	h.t.Helper()
	var res sessionRollbackResult
	h.call(methodSessionRollback, sessionRollbackParams{SessionID: h.sid, RoundID: round, Inclusive: true, RemainingRounds: remaining}, &res)
	return res.Handled
}

func (h *realCLI) updatesOf(kind string) []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []map[string]any
	for _, u := range h.updates {
		if u["sessionUpdate"] == kind {
			out = append(out, u)
		}
	}
	return out
}

func (h *realCLI) replies() string {
	var b strings.Builder
	for _, u := range h.updatesOf("agent_message_chunk") {
		if c, _ := u["content"].(map[string]any); c != nil {
			b.WriteString(fmt.Sprint(c["text"]))
		}
	}
	return b.String()
}

// compactions are the summaries of the finished compactions ("" where the event carried none).
func (h *realCLI) compactions() []string {
	var out []string
	for _, u := range h.updatesOf("context_compaction") {
		if u["status"] == "completed" {
			meta, _ := u["_meta"].(map[string]any)
			s, _ := meta["summary"].(string)
			out = append(out, s)
		}
	}
	return out
}

// bigFiles writes n files of about 12k tokens each: three or four of them fill the window.
func (h *realCLI) bigFiles(n int) []string {
	h.t.Helper()
	var paths []string
	for i := 1; i <= n; i++ {
		var b strings.Builder
		for l := range 900 {
			fmt.Fprintf(&b, "file %d line %d %s\n", i, l, strconv.FormatInt(int64(l*7919%10007), 36)+" lorem ipsum dolor sit amet")
		}
		p := filepath.Join(h.cwd, fmt.Sprintf("part-%02d.txt", i))
		if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
			h.t.Fatal(err)
		}
		paths = append(paths, p)
	}
	return paths
}

// readsThenDone is a long task: one file per step, then the final answer.
func readsThenDone(paths []string, done string) func(modelRequest) modelReply {
	i := 0
	return func(modelRequest) modelReply {
		if i >= len(paths) {
			return modelReply{text: done}
		}
		i++
		return modelReply{text: fmt.Sprintf("step %d", i), calls: []modelCall{{"Read", map[string]any{"file_path": paths[i-1]}}}}
	}
}

func says(text string) func(modelRequest) modelReply {
	return func(modelRequest) modelReply { return modelReply{text: text} }
}

func hasTool(req modelRequest, name string) bool { return slices.Contains(req.tools, name) }
