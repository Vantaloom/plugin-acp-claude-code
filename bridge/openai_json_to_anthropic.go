package bridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"vantaloom.dev/sdk/go/llmwire"
)

type accumToolCall struct {
	id   string
	name string
	args strings.Builder
}

func mapOAIStopToAnthropic(finishReason string, hasTools bool) string {
	switch finishReason {
	case "tool_calls", "function_call":
		return "tool_use"
	case "length", "max_tokens":
		return "max_tokens"
	default:
		if hasTools {
			return "tool_use"
		}
		return "end_turn"
	}
}

func (r *directAnthropicRelay) decodeNonStreamOpenAIToAnthropic(w http.ResponseWriter, body io.Reader, in anthInboundReq) {
	raw, err := io.ReadAll(io.LimitReader(body, 32<<20))
	if err != nil {
		writeAnthropicErr(w, http.StatusBadGateway, "stream_interrupted", err.Error())
		return
	}
	var parsed struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	if uErr := json.Unmarshal(raw, &parsed); uErr != nil {
		writeAnthropicErr(w, http.StatusBadGateway, "invalid_json", uErr.Error())
		return
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		writeAnthropicErr(w, http.StatusBadGateway, "api_error", parsed.Error.Message)
		return
	}
	var contentBlocks []map[string]any
	finish := "end_turn"
	if len(parsed.Choices) > 0 {
		ch := parsed.Choices[0]
		think := ch.Message.ReasoningContent
		if think == "" {
			think = ch.Message.Reasoning
		}
		if think != "" {
			contentBlocks = append(contentBlocks, map[string]any{
				"type":      "thinking",
				"thinking":  think,
				"signature": oaiSyntheticThinkingSig,
			})
		}
		if ch.Message.Content != "" {
			contentBlocks = append(contentBlocks, map[string]any{
				"type": "text",
				"text": ch.Message.Content,
			})
		}
		for i, tc := range ch.Message.ToolCalls {
			var inputObj any = map[string]any{}
			if strings.TrimSpace(tc.Function.Arguments) != "" {
				_ = json.Unmarshal([]byte(tc.Function.Arguments), &inputObj)
			}
			id := tc.ID
			if id == "" {
				id = fmt.Sprintf("toolu_direct_%d", i)
			}
			contentBlocks = append(contentBlocks, map[string]any{
				"type":  "tool_use",
				"id":    id,
				"name":  tc.Function.Name,
				"input": inputObj,
			})
		}
		finish = mapOAIStopToAnthropic(ch.FinishReason, len(ch.Message.ToolCalls) > 0)
	}
	if len(contentBlocks) == 0 {
		contentBlocks = append(contentBlocks, map[string]any{"type": "text", "text": ""})
	}
	msgID := parsed.ID
	if msgID == "" {
		msgID = "msg_direct"
	}
	mName := parsed.Model
	if mName == "" {
		mName = in.Model
	}

	if !in.Stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":            msgID,
			"type":          "message",
			"role":          "assistant",
			"model":         mName,
			"content":       contentBlocks,
			"stop_reason":   finish,
			"stop_sequence": nil,
			"usage": map[string]any{
				"input_tokens":  parsed.Usage.PromptTokens,
				"output_tokens": parsed.Usage.CompletionTokens,
			},
		})
		return
	}

	// Inbound asked for SSE, upstream returned non-stream JSON -> emit valid Anthropic SSE frames (including signature_delta)!
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-store")
	}
	flusher, _ := w.(http.Flusher)
	writeSSE(w, "message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":      msgID,
			"type":    "message",
			"role":    "assistant",
			"model":   mName,
			"content": []any{},
			"usage":   map[string]any{"input_tokens": parsed.Usage.PromptTokens, "output_tokens": 0},
		},
	})
	for idx, blk := range contentBlocks {
		bType, _ := blk["type"].(string)
		switch bType {
		case "thinking":
			writeSSE(w, "content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         idx,
				"content_block": map[string]any{"type": "thinking", "thinking": ""},
			})
			writeSSE(w, "content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": idx,
				"delta": map[string]any{"type": "thinking_delta", "thinking": blk["thinking"]},
			})
			writeSSE(w, "content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": idx,
				"delta": map[string]any{"type": "signature_delta", "signature": oaiSyntheticThinkingSig},
			})
			writeSSE(w, "content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
		case "text":
			writeSSE(w, "content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         idx,
				"content_block": map[string]any{"type": "text", "text": ""},
			})
			if txt, _ := blk["text"].(string); txt != "" {
				writeSSE(w, "content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": idx,
					"delta": map[string]any{"type": "text_delta", "text": txt},
				})
			}
			writeSSE(w, "content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
		case "tool_use":
			argsRaw, _ := json.Marshal(blk["input"])
			writeSSE(w, "content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": idx,
				"content_block": map[string]any{
					"type":  "tool_use",
					"id":    blk["id"],
					"name":  blk["name"],
					"input": map[string]any{},
				},
			})
			writeSSE(w, "content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": idx,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": string(argsRaw)},
			})
			writeSSE(w, "content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
		}
	}
	writeSSE(w, "message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": finish, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": parsed.Usage.CompletionTokens},
	})
	writeSSE(w, "message_stop", map[string]any{"type": "message_stop"})
	if flusher != nil {
		flusher.Flush()
	}
}

func (r *directAnthropicRelay) collectOpenAISSEToAnthropicJSON(w http.ResponseWriter, body io.Reader, in anthInboundReq) {
	var textBuf, thinkBuf strings.Builder
	var tools []*accumToolCall
	toolByIndex := make(map[int]*accumToolCall)
	finishReason := ""
	sawDone := false
	msgID := "msg_direct"
	mName := in.Model
	var inTok, outTok int
	var midErr string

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
		if chunk.ID != "" {
			msgID = chunk.ID
		}
		if chunk.Model != "" {
			mName = chunk.Model
		}
		if chunk.Usage != nil {
			inTok = chunk.Usage.PromptTokens
			outTok = chunk.Usage.CompletionTokens
		}
		if len(chunk.Choices) == 0 {
			return nil
		}
		c0 := chunk.Choices[0]
		if c0.FinishReason != "" {
			finishReason = c0.FinishReason
		}
		if rc := c0.Delta.ReasoningContent; rc != "" {
			thinkBuf.WriteString(rc)
		} else if r2 := c0.Delta.Reasoning; r2 != "" {
			thinkBuf.WriteString(r2)
		}
		if c0.Delta.Content != "" {
			textBuf.WriteString(c0.Delta.Content)
		}
		for _, tc := range c0.Delta.ToolCalls {
			acc := toolByIndex[tc.Index]
			if acc == nil {
				acc = &accumToolCall{id: tc.ID, name: tc.Function.Name}
				toolByIndex[tc.Index] = acc
				tools = append(tools, acc)
			} else {
				if tc.ID != "" && acc.id == "" {
					acc.id = tc.ID
				}
				if tc.Function.Name != "" && acc.name == "" {
					acc.name = tc.Function.Name
				}
			}
			if tc.Function.Arguments != "" {
				acc.args.WriteString(tc.Function.Arguments)
			}
		}
		return nil
	})

	if midErr != "" {
		writeAnthropicErr(w, http.StatusBadGateway, "api_error", midErr)
		return
	}
	if sseErr != nil || (!sawDone && finishReason == "") {
		reason := "stream_truncated: upstream closed SSE stream before completion"
		if sseErr != nil {
			reason = "stream_interrupted: " + sseErr.Error()
		}
		writeAnthropicErr(w, http.StatusBadGateway, "stream_truncated", reason)
		return
	}

	var contentBlocks []map[string]any
	if thinkBuf.Len() > 0 {
		contentBlocks = append(contentBlocks, map[string]any{
			"type":      "thinking",
			"thinking":  thinkBuf.String(),
			"signature": oaiSyntheticThinkingSig,
		})
	}
	if textBuf.Len() > 0 {
		contentBlocks = append(contentBlocks, map[string]any{
			"type": "text",
			"text": textBuf.String(),
		})
	}
	for i, tc := range tools {
		var inputObj any = map[string]any{}
		if s := strings.TrimSpace(tc.args.String()); s != "" {
			_ = json.Unmarshal([]byte(s), &inputObj)
		}
		id := tc.id
		if id == "" {
			id = fmt.Sprintf("toolu_direct_%d", i)
		}
		contentBlocks = append(contentBlocks, map[string]any{
			"type":  "tool_use",
			"id":    id,
			"name":  tc.name,
			"input": inputObj,
		})
	}
	if len(contentBlocks) == 0 {
		contentBlocks = append(contentBlocks, map[string]any{"type": "text", "text": ""})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":            msgID,
		"type":          "message",
		"role":          "assistant",
		"model":         mName,
		"content":       contentBlocks,
		"stop_reason":   mapOAIStopToAnthropic(finishReason, len(tools) > 0),
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":  inTok,
			"output_tokens": outTok,
		},
	})
}
