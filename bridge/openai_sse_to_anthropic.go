package bridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"vantaloom.dev/sdk/go/llmwire"
)

type oaiStreamChunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (r *directAnthropicRelay) streamOpenAISSEToAnthropicSSE(w http.ResponseWriter, body io.Reader, in anthInboundReq) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-store")
	}
	flusher, _ := w.(http.Flusher)

	sentStart := false
	activeKind := "" // "thinking" | "text" | "tool"
	activeBlockIdx := -1
	nextBlockIdx := 0
	toolBlockByOAIIndex := make(map[int]int)
	hasToolCalls := false
	finishReason := ""
	sawDone := false
	var outTok int
	var midErr string

	closeActiveBlock := func() {
		if activeBlockIdx >= 0 {
			if activeKind == "thinking" {
				// Emit `signature_delta` before `content_block_stop` so Claude Code's Anthropic stream accumulator
				// produces a valid `thinking` block; `buildOpenAIChatRequestFromAnthropic` omits signatures on replay.
				writeSSE(w, "content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": activeBlockIdx,
					"delta": map[string]any{"type": "signature_delta", "signature": oaiSyntheticThinkingSig},
				})
			}
			writeSSE(w, "content_block_stop", map[string]any{
				"type":  "content_block_stop",
				"index": activeBlockIdx,
			})
			activeBlockIdx = -1
			activeKind = ""
		}
	}
	ensureMsgStart := func(id, model string, inTok int) {
		if sentStart {
			return
		}
		sentStart = true
		if id == "" {
			id = "msg_direct"
		}
		if model == "" {
			model = in.Model
		}
		writeSSE(w, "message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":      id,
				"type":    "message",
				"role":    "assistant",
				"model":   model,
				"content": []any{},
				"usage":   map[string]any{"input_tokens": inTok, "output_tokens": 0},
			},
		})
	}

	sseErr := llmwire.ReadSSEStream(body, 0, func(_ string, data []byte) error {
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 {
			return nil
		}
		if bytes.Equal(trimmed, []byte("[DONE]")) {
			sawDone = true
			return nil
		}
		var chunk oaiStreamChunk
		if json.Unmarshal(trimmed, &chunk) != nil {
			return nil
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			midErr = chunk.Error.Message
			return nil
		}
		inTok := 0
		if chunk.Usage != nil {
			inTok = chunk.Usage.PromptTokens
			outTok = chunk.Usage.CompletionTokens
		}
		ensureMsgStart(chunk.ID, chunk.Model, inTok)
		if len(chunk.Choices) == 0 {
			return nil
		}
		c0 := chunk.Choices[0]
		if c0.FinishReason != "" {
			finishReason = c0.FinishReason
		}

		think := c0.Delta.ReasoningContent
		if think == "" {
			think = c0.Delta.Reasoning
		}
		if think != "" {
			if activeKind != "thinking" {
				closeActiveBlock()
				activeBlockIdx = nextBlockIdx
				nextBlockIdx++
				activeKind = "thinking"
				writeSSE(w, "content_block_start", map[string]any{
					"type":          "content_block_start",
					"index":         activeBlockIdx,
					"content_block": map[string]any{"type": "thinking", "thinking": ""},
				})
			}
			writeSSE(w, "content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": activeBlockIdx,
				"delta": map[string]any{"type": "thinking_delta", "thinking": think},
			})
			if flusher != nil {
				flusher.Flush()
			}
		}

		if c0.Delta.Content != "" {
			if activeKind != "text" {
				closeActiveBlock()
				activeBlockIdx = nextBlockIdx
				nextBlockIdx++
				activeKind = "text"
				writeSSE(w, "content_block_start", map[string]any{
					"type":          "content_block_start",
					"index":         activeBlockIdx,
					"content_block": map[string]any{"type": "text", "text": ""},
				})
			}
			writeSSE(w, "content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": activeBlockIdx,
				"delta": map[string]any{"type": "text_delta", "text": c0.Delta.Content},
			})
			if flusher != nil {
				flusher.Flush()
			}
		}

		for _, tc := range c0.Delta.ToolCalls {
			hasToolCalls = true
			bIdx, exists := toolBlockByOAIIndex[tc.Index]
			if !exists {
				closeActiveBlock()
				bIdx = nextBlockIdx
				nextBlockIdx++
				toolBlockByOAIIndex[tc.Index] = bIdx
				activeBlockIdx = bIdx
				activeKind = "tool"
				tcID := tc.ID
				if tcID == "" {
					tcID = fmt.Sprintf("toolu_direct_%d", bIdx)
				}
				writeSSE(w, "content_block_start", map[string]any{
					"type":  "content_block_start",
					"index": bIdx,
					"content_block": map[string]any{
						"type":  "tool_use",
						"id":    tcID,
						"name":  tc.Function.Name,
						"input": map[string]any{},
					},
				})
			}
			if tc.Function.Arguments != "" {
				writeSSE(w, "content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": bIdx,
					"delta": map[string]any{"type": "input_json_delta", "partial_json": tc.Function.Arguments},
				})
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		return nil
	})

	if midErr != "" {
		writeSSE(w, "error", map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "api_error",
				"message": midErr,
			},
		})
		if flusher != nil {
			flusher.Flush()
		}
		return
	}
	if sseErr != nil || (!sawDone && finishReason == "") {
		msg := "stream_truncated: upstream closed SSE stream before [DONE]"
		if sseErr != nil {
			msg = "stream_interrupted: " + sseErr.Error()
		}
		writeSSE(w, "error", map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "api_error",
				"message": msg,
			},
		})
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	ensureMsgStart("msg_direct", in.Model, 0)
	closeActiveBlock()
	writeSSE(w, "message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": mapOAIStopToAnthropic(finishReason, hasToolCalls), "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": outTok},
	})
	writeSSE(w, "message_stop", map[string]any{"type": "message_stop"})
	if flusher != nil {
		flusher.Flush()
	}
}

func writeSSE(w http.ResponseWriter, event string, data any) {
	raw, _ := json.Marshal(data)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, string(raw))
}

func writeAnthropicErr(w http.ResponseWriter, status int, errType string, msg string) {
	if status < 400 {
		status = http.StatusBadGateway
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": msg,
		},
	})
}
