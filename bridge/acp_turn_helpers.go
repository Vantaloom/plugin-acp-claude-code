package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

func (b *Bridge) emitUpdate(sessionID string, update map[string]any) {
	_ = b.acpPeer.Notify(acp.MethodSessionUpdate, map[string]any{
		"sessionId": sessionID,
		"update":    update,
	})
}

func (b *Bridge) getSession(id string) *claudeSession {
	b.mu.RLock()
	s := b.sessions[strings.TrimSpace(id)]
	b.mu.RUnlock()
	return s
}

func (b *Bridge) cancelActiveTurn(s *claudeSession) {
	b.finishAndInterruptActiveTurn(s, turnOutcome{cancelled: true})
}

func (b *Bridge) abortActiveTurnWithError(s *claudeSession, errMsg string) {
	if strings.TrimSpace(errMsg) == "" {
		errMsg = "claude API request failed"
	}
	b.finishAndInterruptActiveTurn(s, turnOutcome{isErr: true, errMsg: errMsg})
}

func (b *Bridge) finishAndInterruptActiveTurn(s *claudeSession, outcome turnOutcome) {
	if s == nil {
		return
	}
	s.mu.Lock()
	ts := s.activeTurn
	hasProc := s.mp != nil
	var finishedSeq uint64
	hadTools := false
	if ts != nil {
		finishedSeq = ts.seq
		hadTools = len(ts.seenTools) > 0
		s.activeTurn = nil
		s.drainingSeq = finishedSeq
		select {
		case ts.doneCh <- outcome:
		default:
		}
	}
	s.mu.Unlock()

	if !hasProc || finishedSeq == 0 {
		return
	}

	// Send `interrupt` control_request asynchronously. When tools (`Bash`) were running, always wait
	// for the real trailing `"result"` frame (or `waitTurnDrainBeforePrompt`'s process-recycle deadline)
	// so late `tool_result` / `error_during_execution` frames from Windows `taskkill` NEVER leak into the next turn!
	go func(seq uint64, waitForResultOnly bool) {
		intCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = b.sendControlRequest(intCtx, s, "intr", map[string]any{"subtype": "interrupt"}, 2*time.Second)
		if !waitForResultOnly {
			time.AfterFunc(1500*time.Millisecond, func() {
				s.mu.Lock()
				if s.activeTurn == nil && s.turnInFlight && s.drainingSeq == seq {
					s.markTurnDrainedLocked()
				}
				s.mu.Unlock()
			})
		}
	}(finishedSeq, hadTools)
}

func (b *Bridge) waitTurnDrainBeforePrompt(ctx context.Context, s *claudeSession) error {
	s.mu.Lock()
	if !s.turnInFlight {
		s.mu.Unlock()
		return nil
	}
	waitCh := s.drainSignal
	s.mu.Unlock()
	if waitCh == nil {
		return nil
	}

	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()

	select {
	case <-waitCh:
		return nil
	case <-ctx.Done():
		return &acp.RPCError{Code: acp.CodeRequestCancelled, Message: "cancelled"}
	case <-timer.C:
		s.stopProcess()
		b.endLostTasks(s)
		return b.ensureClaudeProcess(s)
	}
}

func buildClaudeUserContentBlocks(prompt []acp.ContentBlock) []map[string]any {
	var out []map[string]any
	for _, blk := range prompt {
		switch strings.ToLower(strings.TrimSpace(blk.Type)) {
		case "", "text":
			if blk.Text != "" {
				out = append(out, map[string]any{
					"type": "text",
					"text": blk.Text,
				})
			}

		case "image":
			if rawB64 := strings.TrimSpace(blk.Data); rawB64 != "" {
				mt := strings.TrimSpace(blk.MimeType)
				if strings.HasPrefix(rawB64, "data:") {
					if comma := strings.IndexByte(rawB64, ','); comma > 0 {
						hdr := rawB64[5:comma]
						if semi := strings.IndexByte(hdr, ';'); semi > 0 {
							mt = hdr[:semi]
						}
						rawB64 = rawB64[comma+1:]
					}
				}
				if mt == "" {
					mt = "image/png"
				}
				out = append(out, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": mt,
						"data":       rawB64,
					},
				})
				continue
			}
			uri := strings.TrimSpace(blk.URI)
			if strings.HasPrefix(uri, "data:") {
				if comma := strings.IndexByte(uri, ','); comma > 0 {
					mt := strings.TrimSpace(blk.MimeType)
					hdr := uri[5:comma]
					if semi := strings.IndexByte(hdr, ';'); semi > 0 && hdr[:semi] != "" {
						mt = hdr[:semi]
					}
					if mt == "" {
						mt = "image/png"
					}
					out = append(out, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mt,
							"data":       uri[comma+1:],
						},
					})
				}
				continue
			}
			if uri != "" {
				out = append(out, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type": "url",
						"url":  uri,
					},
				})
			}

		case "resource":
			var res struct {
				URI      string `json:"uri"`
				MimeType string `json:"mimeType"`
				Text     string `json:"text"`
				Blob     string `json:"blob"`
			}
			if len(blk.Resource) > 0 && json.Unmarshal(blk.Resource, &res) == nil {
				mt := strings.TrimSpace(res.MimeType)
				if mt == "" {
					mt = strings.TrimSpace(blk.MimeType)
				}
				if strings.HasPrefix(strings.ToLower(mt), "image/") && strings.TrimSpace(res.Blob) != "" {
					out = append(out, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mt,
							"data":       strings.TrimSpace(res.Blob),
						},
					})
					continue
				}
				uri := strings.TrimSpace(res.URI)
				if uri == "" {
					uri = strings.TrimSpace(blk.URI)
				}
				body := res.Text
				if body == "" {
					body = blk.Text
				}
				out = append(out, map[string]any{
					"type": "text",
					"text": fmt.Sprintf("<attached_resource uri=%q mimeType=%q>\n%s\n</attached_resource>", uri, mt, body),
				})
			} else if blk.Text != "" || blk.URI != "" {
				out = append(out, map[string]any{
					"type": "text",
					"text": fmt.Sprintf("<attached_resource uri=%q>%s</attached_resource>", blk.URI, blk.Text),
				})
			}

		case "resource_link":
			label := blk.Name
			if label == "" {
				label = blk.Title
			}
			txt := fmt.Sprintf("<attached_resource_link uri=%q name=%q mimeType=%q/>", blk.URI, label, blk.MimeType)
			if blk.Text != "" {
				txt += "\n" + blk.Text
			}
			out = append(out, map[string]any{
				"type": "text",
				"text": txt,
			})
		}
	}
	return out
}
