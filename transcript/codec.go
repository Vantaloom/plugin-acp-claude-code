// Package transcript lists, imports, and exports Claude Code session transcripts
// (`<config>/projects/<project>/<id>.jsonl`) to and from Vantaloom's canonical `CanonicalRound[]` model.
package transcript

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/fsutil"
)

func DefaultClaudeHome() string {
	if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".claude")
}

func SameWorkspacePathForOS(goos, a, b string) bool {
	return fsutil.SameWorkspacePathForOS(goos, a, b)
}

// ExportClaudeTranscript writes `CanonicalRound[]` to a standard Claude Code `.jsonl` transcript file
// (without forging cryptographic thinking signatures).
func ExportClaudeTranscript(destPath, sessionID, title, cwd string, rounds []*acphostv1.CanonicalRound) (string, uint64, error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		sid = fmt.Sprintf("vtl-claude-%d", time.Now().UnixMilli())
	}
	dest := strings.TrimSpace(destPath)
	if dest == "" {
		base := DefaultClaudeHome()
		if base == "" {
			base = os.TempDir()
		}
		dest = filepath.Join(base, "projects", "vantaloom-exports", sid+".jsonl")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", 0, err
	}

	var buf bytes.Buffer
	writeLine := func(v any) {
		raw, err := json.Marshal(v)
		if err == nil {
			buf.Write(raw)
			buf.WriteByte('\n')
		}
	}

	if strings.TrimSpace(title) != "" {
		writeLine(map[string]any{
			"type":    "summary",
			"summary": strings.TrimSpace(title),
		})
	}

	for _, r := range rounds {
		ts := time.UnixMilli(r.GetStartedAtUnixMs()).UTC().Format(time.RFC3339Nano)
		if r.GetStartedAtUnixMs() <= 0 {
			ts = time.Now().UTC().Format(time.RFC3339Nano)
		}
		for _, it := range r.GetItems() {
			switch it.GetKind() {
			case "user":
				writeLine(map[string]any{
					"type":      "user",
					"sessionId": sid,
					"cwd":       cwd,
					"timestamp": ts,
					"message": map[string]any{
						"role":    "user",
						"content": it.GetText(),
					},
				})
			case "tool":
				var inputAny any
				if json.Unmarshal([]byte(it.GetArgumentsJson()), &inputAny) != nil || inputAny == nil {
					inputAny = map[string]any{}
				}
				callID := it.GetCallId()
				if callID == "" {
					callID = fmt.Sprintf("toolu_%d", buf.Len())
				}
				writeLine(map[string]any{
					"type":      "assistant",
					"sessionId": sid,
					"cwd":       cwd,
					"timestamp": ts,
					"message": map[string]any{
						"role": "assistant",
						"content": []map[string]any{{
							"type":  "tool_use",
							"id":    callID,
							"name":  it.GetToolName(),
							"input": inputAny,
						}},
					},
				})
				writeLine(map[string]any{
					"type":      "user",
					"sessionId": sid,
					"cwd":       cwd,
					"timestamp": ts,
					"message": map[string]any{
						"role": "user",
						"content": []map[string]any{{
							"type":        "tool_result",
							"tool_use_id": callID,
							"content":     it.GetOutputText(),
							"is_error":    it.GetIsError(),
						}},
					},
				})
			case "assistant":
				writeLine(map[string]any{
					"type":      "assistant",
					"sessionId": sid,
					"cwd":       cwd,
					"timestamp": ts,
					"message": map[string]any{
						"role": "assistant",
						"content": []map[string]any{{
							"type": "text",
							"text": it.GetText(),
						}},
					},
				})
			}
		}
	}

	data := buf.Bytes()
	if err := fsutil.AtomicWriteFile(dest, data, true); err != nil {
		return "", 0, err
	}
	return dest, uint64(len(data)), nil
}
