package transcript

// What one line of a Claude Code transcript is, read the way the CLI itself replays it: most `user` lines are not
// something the person typed (tool results, skill text, compaction summaries, slash-command echoes, background task
// notifications), and some `assistant` lines are not the model (API errors, synthetic replies).

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// maxLineBytes bounds one transcript line (images are inline base64); a longer line fails the read with the file named.
const maxLineBytes = 64 << 20

type row struct {
	Type             string `json:"type"`
	Cwd              string `json:"cwd"`
	Timestamp        string `json:"timestamp"`
	IsSidechain      bool   `json:"isSidechain"`
	IsMeta           bool   `json:"isMeta"`
	IsCompactSummary bool   `json:"isCompactSummary"`
	TranscriptOnly   bool   `json:"isVisibleInTranscriptOnly"`
	IsAPIError       bool   `json:"isApiErrorMessage"`
	TurnOrigin       string `json:"turnOrigin"`
	// title lines
	Summary     string `json:"summary"`
	AITitle     string `json:"aiTitle"`
	CustomTitle string `json:"customTitle"`
	Message     struct {
		ID      string          `json:"id"`
		Role    string          `json:"role"`
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// wantedTypes are the line types a reader decodes; everything else (attachments, file snapshots, request blobs — most
// of a big transcript's bytes) is passed over without parsing. An escaped occurrence inside a string never matches
// (its quotes carry backslashes), so the test only lets through lines of these types, plus a rare false positive.
var wantedTypes = [][]byte{
	[]byte(`"type":"user"`), []byte(`"type":"assistant"`),
	[]byte(`"type":"custom-title"`), []byte(`"type":"ai-title"`), []byte(`"type":"summary"`),
}

func wanted(line []byte) bool {
	for _, t := range wantedTypes {
		if bytes.Contains(line, t) {
			return true
		}
	}
	return false
}

// skipped: lines that are never part of the conversation the person and the model had.
func (r *row) skipped() bool {
	return r.IsSidechain || r.IsMeta || r.IsCompactSummary || r.TranscriptOnly || r.IsAPIError
}

func (r *row) at() int64 { return parseISOUnixMs(r.Timestamp) }

// titles collects the three kinds of title line; the newest of each wins, a title the person set beats the CLI's.
type titles struct{ custom, ai, summary string }

func (t *titles) take(r *row) bool {
	switch r.Type {
	case "custom-title":
		if v := strings.TrimSpace(r.CustomTitle); v != "" {
			t.custom = v
		}
	case "ai-title":
		if v := strings.TrimSpace(r.AITitle); v != "" {
			t.ai = v
		}
	case "summary":
		if v := strings.TrimSpace(r.Summary); v != "" {
			t.summary = v
		}
	default:
		return false
	}
	return true
}

// promptTitle is the fallback title: the first prompt the person typed, else the first slash command they ran.
type promptTitle struct{ prompt, command string }

func (p *promptTitle) offer(text string) {
	if strings.HasPrefix(text, "/") {
		if p.command == "" {
			p.command = text
		}
	} else if p.prompt == "" {
		p.prompt = text
	}
}

func (p *promptTitle) best() string {
	if p.prompt != "" {
		return p.prompt
	}
	return p.command
}

func (t *titles) best() string {
	for _, v := range []string{t.custom, t.ai, t.summary} {
		if v != "" {
			return v
		}
	}
	return ""
}

type userKind int

const (
	userSkip       userKind = iota
	userPrompt              // something the person sent (typed text, a slash command)
	userNotice              // shown to the model but not typed: a background task notification, a `!` shell command
	userToolResult          // results of the previous assistant line's tool calls
)

var (
	tagRe         = regexp.MustCompile(`^<([a-zA-Z][\w-]*)>`)
	commandNameRe = regexp.MustCompile(`(?s)<command-name>\s*(.*?)\s*</command-name>`)
	commandArgsRe = regexp.MustCompile(`(?s)<command-args>\s*(.*?)\s*</command-args>`)
)

// classifyUser says what a (non-skipped) user line is and gives its text (label names a notice) or its tool results.
// The content is decoded once: tool results of screenshots make up most of a big transcript's bytes.
func classifyUser(r *row) (kind userKind, text, label string, results []toolResult) {
	text, results = userContent(r.Message.Content)
	if len(results) > 0 {
		return userToolResult, "", "", results
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.HasPrefix(trimmed, "[Request interrupted by user") {
		return userSkip, "", "", nil
	}
	if r.TurnOrigin == "task_notification" {
		return userNotice, trimmed, "任务通知", nil
	}
	if m := tagRe.FindStringSubmatch(trimmed); m != nil {
		switch m[1] {
		case "local-command-caveat", "local-command-stdout", "local-command-stderr":
			return userSkip, "", "", nil
		case "command-name", "command-message":
			name := firstSubmatch(commandNameRe, trimmed)
			if name == "" {
				return userSkip, "", "", nil
			}
			if args := firstSubmatch(commandArgsRe, trimmed); args != "" {
				name += " " + args
			}
			return userPrompt, name, "", nil
		case "task-notification":
			return userNotice, trimmed, "任务通知", nil
		case "bash-input", "bash-stdout", "bash-stderr":
			return userNotice, trimmed, "命令", nil
		}
	}
	return userPrompt, trimmed, "", nil
}

func firstSubmatch(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); len(m) >= 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

type toolResult struct {
	id     string
	output string
	isErr  bool
}

// userContent reads a user message: plain text, or blocks — text (an image is named, not inlined) or tool results.
func userContent(raw json.RawMessage) (string, []toolResult) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", nil
	}
	switch trimmed[0] {
	case '"':
		var s string
		_ = json.Unmarshal(trimmed, &s)
		return s, nil
	case '[':
	default:
		return "", nil
	}
	var blocks []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		ToolUseID string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
		IsError   bool            `json:"is_error"`
	}
	if json.Unmarshal(trimmed, &blocks) != nil {
		return "", nil
	}
	var parts []string
	var results []toolResult
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		case "image":
			parts = append(parts, "[image]")
		case "tool_result":
			if b.ToolUseID != "" {
				results = append(results, toolResult{id: b.ToolUseID, output: toolResultText(b.Content), isErr: b.IsError})
			}
		}
	}
	return strings.Join(parts, "\n"), results
}

func toolResultText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	switch trimmed[0] {
	case '"':
		var s string
		_ = json.Unmarshal(trimmed, &s)
		return s
	case '[':
		var nested []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(trimmed, &nested) != nil {
			return ""
		}
		var parts []string
		for _, n := range nested {
			switch n.Type {
			case "text":
				if n.Text != "" {
					parts = append(parts, n.Text)
				}
			case "image":
				parts = append(parts, "[image]")
			}
		}
		return strings.Join(parts, "\n")
	}
	if t := string(trimmed); t != "null" {
		return t
	}
	return ""
}

func parseISOUnixMs(ts string) int64 {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(ts))
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}
