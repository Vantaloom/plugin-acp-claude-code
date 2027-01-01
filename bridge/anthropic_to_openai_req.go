package bridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"vantaloom.dev/sdk/go/llmwire"
)

type anthInboundReq struct {
	Metadata *struct {
		UserID string `json:"user_id"`
	} `json:"metadata"`
	Model         string            `json:"model"`
	Stream        bool              `json:"stream"`
	MaxTokens     int               `json:"max_tokens"`
	System        json.RawMessage   `json:"system"`
	Messages      []anthInboundMsg  `json:"messages"`
	Tools         []anthInboundTool `json:"tools"`
	ToolChoice    json.RawMessage   `json:"tool_choice"`
	Temperature   *float64          `json:"temperature"`
	TopP          *float64          `json:"top_p"`
	StopSequences []string          `json:"stop_sequences"`
	Thinking      *struct {
		Type         string `json:"type"`
		BudgetTokens int    `json:"budget_tokens"`
	} `json:"thinking"`
	OutputConfig *struct {
		Effort string `json:"effort"`
	} `json:"output_config"`
}

type anthInboundMsg struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthInboundTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

func extractAnthropicSystemText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var asStr string
	if json.Unmarshal(trimmed, &asStr) == nil {
		return strings.TrimSpace(asStr)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

func stringifyToolResultContent(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var asStr string
	if json.Unmarshal(trimmed, &asStr) == nil {
		return asStr
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return string(trimmed)
}

func buildOpenAIChatRequestFromAnthropic(in anthInboundReq, stripReasoning bool, stripStreamOpts bool) ([]byte, error) {
	model := strings.TrimSpace(in.Model)
	if idx := strings.Index(model, "::"); idx >= 0 && idx+2 < len(model) {
		model = model[idx+2:]
	}
	var oaiMsgs []map[string]any
	if sysTxt := extractAnthropicSystemText(in.System); sysTxt != "" {
		oaiMsgs = append(oaiMsgs, map[string]any{
			"role":    "system",
			"content": sysTxt,
		})
	}

	for _, m := range in.Messages {
		trimmed := bytes.TrimSpace(m.Content)
		var asStr string
		if json.Unmarshal(trimmed, &asStr) == nil {
			oaiMsgs = append(oaiMsgs, map[string]any{
				"role":    m.Role,
				"content": asStr,
			})
			continue
		}
		var blocks []struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			Thinking  string          `json:"thinking"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
			ToolUseID string          `json:"tool_use_id"`
			Content   json.RawMessage `json:"content"`
			IsError   bool            `json:"is_error"`
			Source    *struct {
				Type      string `json:"type"`
				MediaType string `json:"media_type"`
				Data      string `json:"data"`
				URL       string `json:"url"`
			} `json:"source"`
		}
		if json.Unmarshal(trimmed, &blocks) != nil {
			continue
		}

		if m.Role == "assistant" {
			var textParts []string
			var thinkParts []string
			var toolCalls []map[string]any
			for i, b := range blocks {
				switch b.Type {
				case "thinking":
					if b.Thinking != "" {
						thinkParts = append(thinkParts, b.Thinking)
					}
				case "text":
					if b.Text != "" {
						textParts = append(textParts, b.Text)
					}
				case "tool_use":
					args := strings.TrimSpace(string(b.Input))
					if args == "" || args == "null" {
						args = "{}"
					}
					tcID := b.ID
					if tcID == "" {
						tcID = fmt.Sprintf("call_%d", i)
					}
					toolCalls = append(toolCalls, map[string]any{
						"id":   tcID,
						"type": "function",
						"function": map[string]any{
							"name":      b.Name,
							"arguments": args,
						},
					})
				}
			}
			msgObj := map[string]any{
				"role": "assistant",
			}
			if len(textParts) > 0 {
				msgObj["content"] = strings.Join(textParts, "")
			} else if len(toolCalls) > 0 {
				msgObj["content"] = nil
			} else {
				msgObj["content"] = ""
			}
			// Never replay `reasoning_content` to OpenAI endpoints that rejected reasoning fields (`stripReasoning == true`),
			// and never forward Anthropic `signature` fields to OpenAI!
			if !stripReasoning && len(thinkParts) > 0 {
				msgObj["reasoning_content"] = strings.Join(thinkParts, "")
			}
			if len(toolCalls) > 0 {
				msgObj["tool_calls"] = toolCalls
			}
			oaiMsgs = append(oaiMsgs, msgObj)
			continue
		}

		var userParts []map[string]any
		onlyText := true
		var textBuf strings.Builder
		for _, b := range blocks {
			switch b.Type {
			case "tool_result":
				outStr := stringifyToolResultContent(b.Content)
				if b.IsError && outStr != "" && !strings.HasPrefix(outStr, "Error:") {
					outStr = "Error: " + outStr
				}
				oaiMsgs = append(oaiMsgs, map[string]any{
					"role":         "tool",
					"tool_call_id": b.ToolUseID,
					"content":      outStr,
				})
			case "text":
				if b.Text != "" {
					textBuf.WriteString(b.Text)
					userParts = append(userParts, map[string]any{
						"type": "text",
						"text": b.Text,
					})
				}
			case "image":
				if b.Source != nil {
					imgURL := b.Source.URL
					if b.Source.Type == "base64" && b.Source.Data != "" {
						mt := b.Source.MediaType
						if mt == "" {
							mt = "image/png"
						}
						imgURL = "data:" + mt + ";base64," + b.Source.Data
					}
					if imgURL != "" {
						onlyText = false
						userParts = append(userParts, map[string]any{
							"type":      "image_url",
							"image_url": map[string]any{"url": imgURL},
						})
					}
				}
			}
		}
		if len(userParts) > 0 {
			if onlyText {
				oaiMsgs = append(oaiMsgs, map[string]any{
					"role":    "user",
					"content": textBuf.String(),
				})
			} else {
				oaiMsgs = append(oaiMsgs, map[string]any{
					"role":    "user",
					"content": userParts,
				})
			}
		}
	}

	var oaiTools []map[string]any
	for _, t := range in.Tools {
		if strings.TrimSpace(t.Name) == "" {
			continue
		}
		if len(bytes.TrimSpace(t.InputSchema)) == 0 && t.Type != "" && t.Type != "custom" {
			continue
		}
		schema := t.InputSchema
		if len(bytes.TrimSpace(schema)) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		oaiTools = append(oaiTools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  schema,
			},
		})
	}

	payload := map[string]any{
		"model":    model,
		"messages": oaiMsgs,
		"stream":   true,
	}
	if in.Metadata != nil && in.Metadata.UserID != "" {
		payload["user"] = in.Metadata.UserID
	}
	if !stripStreamOpts {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if in.MaxTokens > 0 {
		payload["max_tokens"] = in.MaxTokens
	}
	if len(oaiTools) > 0 {
		payload["tools"] = oaiTools
		if len(bytes.TrimSpace(in.ToolChoice)) > 0 {
			var tc struct {
				DisableParallel *bool  `json:"disable_parallel_tool_use"`
				Type            string `json:"type"`
				Name            string `json:"name"`
			}
			if json.Unmarshal(in.ToolChoice, &tc) == nil {
				if tc.DisableParallel != nil {
					payload["parallel_tool_calls"] = !*tc.DisableParallel
				}
				switch tc.Type {
				case "auto":
					payload["tool_choice"] = "auto"
				case "any":
					payload["tool_choice"] = "required"
				case "none":
					payload["tool_choice"] = "none"
				case "tool":
					if tc.Name != "" {
						payload["tool_choice"] = map[string]any{
							"type":     "function",
							"function": map[string]any{"name": tc.Name},
						}
					}
				}
			}
		}
	}
	if len(in.StopSequences) > 0 {
		payload["stop"] = in.StopSequences
	}
	if !stripReasoning {
		eff := ""
		if in.OutputConfig != nil && strings.TrimSpace(in.OutputConfig.Effort) != "" {
			eff = strings.ToLower(strings.TrimSpace(in.OutputConfig.Effort))
		} else if in.Thinking != nil && (in.Thinking.Type == "enabled" || in.Thinking.Type == "adaptive") {
			switch {
			case in.Thinking.BudgetTokens >= 16000:
				eff = "high"
			case in.Thinking.BudgetTokens > 0 && in.Thinking.BudgetTokens <= 2048:
				eff = "low"
			}
		}
		if eff == "max" || eff == "xhigh" {
			eff = "high"
		}
		if eff == "low" || eff == "medium" || eff == "high" {
			payload["reasoning_effort"] = eff
		}
	}
	if in.Temperature != nil {
		payload["temperature"] = *in.Temperature
	}
	if in.TopP != nil {
		payload["top_p"] = *in.TopP
	}
	return json.Marshal(payload)
}

func (r *directAnthropicRelay) translateViaOpenAIChatV1(w http.ResponseWriter, req *http.Request, rawBody []byte) {
	var in anthInboundReq
	if err := json.Unmarshal(rawBody, &in); err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	targetURL, _ := llmwire.NormalizeEndpointURL(r.rawBaseURL, "openai-v1")
	if strings.TrimSpace(targetURL) == "" {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", "empty upstream openai URL")
		return
	}

	source := llmwire.CaptureRelaySource(req)
	var resp *http.Response
	stripReasoning := false
	stripStreamOpts := false
	for attempt := 0; attempt < 2; attempt++ {
		oaiBytes, err := buildOpenAIChatRequestFromAnthropic(in, stripReasoning, stripStreamOpts)
		if err != nil {
			writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		upReq, err := source.Request(req.Context(), http.MethodPost, targetURL, oaiBytes, true)
		if err != nil {
			writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		upReq.Header.Set("Content-Type", "application/json")
		upReq.Header.Set("Accept", "text/event-stream, application/json")
		r.applyUpstreamHeaders(upReq.Header, false)

		res, doErr := r.client.Do(upReq)
		if doErr != nil {
			writeAnthropicErr(w, http.StatusFailedDependency, "connection_failed", "connection_failed: "+doErr.Error())
			return
		}
		if res.StatusCode == http.StatusNoContent || res.StatusCode == http.StatusResetContent {
			defer res.Body.Close()
			llmwire.RelayResponse(w, res, nil)
			return
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			resp = res
			break
		}
		errBody := string(llmwire.InspectRelayRejection(res))
		lowErr := strings.ToLower(errBody)
		if (res.StatusCode == 400 || res.StatusCode == 422) && attempt == 0 &&
			(llmwire.IsUnsupportedChatOption(lowErr) || strings.Contains(lowErr, "reasoning_content")) {
			res.Body.Close()
			stripReasoning = true
			stripStreamOpts = true
			continue
		}
		defer res.Body.Close()
		llmwire.RelayResponse(w, res, nil)
		return
	}
	defer resp.Body.Close()
	decoded, err := llmwire.OpenRelayResponseBody(resp)
	if err != nil {
		writeAnthropicErr(w, http.StatusBadGateway, "api_error", err.Error())
		return
	}
	defer decoded.Close()
	w, finish := llmwire.TranslatedResponse(w, resp)
	defer finish()

	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		r.decodeNonStreamOpenAIToAnthropic(w, decoded, in)
		return
	}
	if !in.Stream {
		r.collectOpenAISSEToAnthropicJSON(w, decoded, in)
		return
	}
	r.streamOpenAISSEToAnthropicSSE(w, decoded, in)
}
