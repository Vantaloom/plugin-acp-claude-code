package bridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"vantaloom.dev/sdk/go/llmwire"
)

const oaiSyntheticThinkingSig = "vtl_oai_thinking_sig"

// directAnthropicRelay is an in-process loopback (`127.0.0.1:0`) Anthropic `/v1/messages` <-> OpenAI `/v1/chat/completions`
// bridge used exclusively in `Claude Code` Dedicated Direct (`DirectTrack`) mode so users can point Claude Code directly
// at native Messages endpoints and explicitly selected Chat Completions endpoints.
type directAnthropicRelay struct {
	rawBaseURL string
	apiKey     string
	headers    map[string]string
	client     *http.Client
	ln         net.Listener
	srv        *http.Server
}

func startDirectAnthropicRelay(rawBaseURL, apiKey, headersJSON string) (*directAnthropicRelay, error) {
	trimmedURL := strings.TrimSpace(rawBaseURL)
	if trimmedURL == "" {
		return nil, errors.New("direct relay requires a non-empty base URL")
	}
	var hdrs map[string]string
	if strings.TrimSpace(headersJSON) != "" {
		if err := json.Unmarshal([]byte(headersJSON), &hdrs); err != nil {
			return nil, err
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	r := &directAnthropicRelay{
		rawBaseURL: trimmedURL,
		apiKey:     strings.TrimSpace(apiKey),
		headers:    hdrs,
		client:     llmwire.UpstreamHTTPClientForTarget(trimmedURL, os.Getenv("VTL_OUTBOUND_PROXY_URL")),
		ln:         ln,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages/count_tokens", r.handleCountTokens)
	mux.HandleFunc("/messages/count_tokens", r.handleCountTokens)
	mux.HandleFunc("/v1/models", r.handleModels)
	mux.HandleFunc("/models", r.handleModels)
	mux.HandleFunc("/v1/messages", r.handleMessages)
	mux.HandleFunc("/messages", r.handleMessages)
	r.srv = &http.Server{Handler: mux}
	go func() {
		_ = r.srv.Serve(ln)
	}()
	return r, nil
}

func (r *directAnthropicRelay) BaseURL() string {
	if r == nil || r.ln == nil {
		return ""
	}
	return "http://" + r.ln.Addr().String()
}

func (r *directAnthropicRelay) Close() {
	if r == nil {
		return
	}
	if r.srv != nil {
		_ = r.srv.Close()
	}
	if r.ln != nil {
		_ = r.ln.Close()
	}
}

// Claude Code speaks Messages. Only opt into conversion when the user
// supplies the concrete Chat Completions endpoint, never by guessing a host.
func (r *directAnthropicRelay) usesNativeMessages() bool {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(r.rawBaseURL), "#"))
	if err != nil {
		return true
	}
	path := strings.ToLower(strings.TrimRight(u.Path, "/"))
	return !strings.HasSuffix(path, "/chat/completions") && !strings.HasSuffix(path, "/chat/completion")
}

func (r *directAnthropicRelay) nativeURL(req *http.Request, count bool) string {
	target, _ := llmwire.NormalizeEndpointURL(r.rawBaseURL, "anthropic-v1")
	u, e := url.Parse(target)
	if e != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	if !strings.HasSuffix(strings.TrimSpace(r.rawBaseURL), "#") && strings.HasSuffix(u.Path, "/v1/message") {
		u.Path += "s"
	}
	if count {
		u.Path = strings.TrimRight(u.Path, "/") + "/count_tokens"
	}
	params := u.Query()
	if beta := req.URL.Query().Get("beta"); beta != "" && !params.Has("beta") {
		params.Set("beta", beta)
		u.RawQuery = params.Encode()
	}
	return u.String()
}
func (r *directAnthropicRelay) nativeHeaders(dst, src http.Header) {
	for _, key := range []string{"User-Agent", "X-App", "Accept", "Anthropic-Beta", "Anthropic-Version", "X-Stainless-Lang", "X-Stainless-Package-Version", "X-Stainless-OS", "X-Stainless-Arch", "X-Stainless-Runtime", "X-Stainless-Runtime-Version", "X-Stainless-Retry-Count", "X-Stainless-Timeout"} {
		if v := src.Get(key); v != "" {
			dst.Set(key, v)
		}
	}
	r.applyUpstreamHeaders(dst, true)
}

func (r *directAnthropicRelay) applyUpstreamHeaders(h http.Header, anthropicNative bool) {
	h.Set("Content-Type", "application/json")
	if r.apiKey != "" {
		if anthropicNative {
			h.Set("x-api-key", r.apiKey)
			h.Set("Authorization", "Bearer "+r.apiKey)
		} else {
			h.Set("Authorization", "Bearer "+r.apiKey)
		}
	}
	if anthropicNative && h.Get("anthropic-version") == "" {
		h.Set("anthropic-version", "2023-06-01")
	}
	for k, v := range r.headers {
		if strings.TrimSpace(k) != "" {
			h.Set(strings.TrimSpace(k), v)
		}
	}
}

func estimateAnthropicInputTokensExcludingBase64Images(rawBody []byte) int {
	var in anthInboundReq
	if json.Unmarshal(rawBody, &in) != nil {
		return max(1, len(rawBody)/4)
	}
	charBudget := len(extractAnthropicSystemText(in.System))
	imageTokens := 0

	for _, t := range in.Tools {
		charBudget += len(t.Name) + len(t.Description) + len(t.InputSchema)
	}
	for _, m := range in.Messages {
		trimmed := bytes.TrimSpace(m.Content)
		var asStr string
		if json.Unmarshal(trimmed, &asStr) == nil {
			charBudget += len(asStr)
			continue
		}
		var blocks []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
			Content  json.RawMessage `json:"content"`
			Source   *struct {
				Type string `json:"type"`
				URL  string `json:"url"`
			} `json:"source"`
		}
		if json.Unmarshal(trimmed, &blocks) != nil {
			charBudget += len(trimmed)
			continue
		}
		for _, b := range blocks {
			switch b.Type {
			case "image":
				// Flat token budget per image rather than dividing megabytes of base64 `source.data` by 4!
				imageTokens += 1000
			case "tool_result":
				charBudget += estimateToolResultCharsExcludingImages(b.Content, &imageTokens)
			default:
				charBudget += len(b.Text) + len(b.Thinking) + len(b.Name) + len(b.Input)
			}
		}
	}
	return max(1, (charBudget/4)+imageTokens)
}

func estimateToolResultCharsExcludingImages(raw json.RawMessage, imageTokens *int) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0
	}
	var asStr string
	if json.Unmarshal(trimmed, &asStr) == nil {
		return len(asStr)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &blocks) == nil {
		total := 0
		for _, b := range blocks {
			if b.Type == "image" {
				*imageTokens += 1000
			} else {
				total += len(b.Text)
			}
		}
		return total
	}
	return len(trimmed)
}

func (r *directAnthropicRelay) handleCountTokens(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(io.LimitReader(req.Body, 32<<20))
	if err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	if r.usesNativeMessages() {
		msgURL := r.nativeURL(req, true)
		if strings.TrimSpace(msgURL) == "" {
			writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", "empty upstream anthropic URL")
			return
		}
		countURL := msgURL
		sanitized := sanitizeForgedThinkingSignaturesForNativeAnthropic(body)
		upReq, reqErr := http.NewRequestWithContext(req.Context(), http.MethodPost, countURL, bytes.NewReader(sanitized))
		if reqErr != nil {
			writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", reqErr.Error())
			return
		}
		r.nativeHeaders(upReq.Header, req.Header)
		resp, doErr := r.client.Do(upReq)
		if doErr != nil {
			writeAnthropicErr(w, http.StatusBadGateway, "api_error", doErr.Error())
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}

	approx := estimateAnthropicInputTokensExcludingBase64Images(body)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"input_tokens": approx})
}

func (r *directAnthropicRelay) handleModels(w http.ResponseWriter, req *http.Request) {
	modelsURL, _ := llmwire.NormalizeEndpointURL(r.rawBaseURL, "models")
	if strings.TrimSpace(modelsURL) == "" {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", "empty upstream models URL")
		return
	}
	upReq, err := http.NewRequestWithContext(req.Context(), http.MethodGet, modelsURL, nil)
	if err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if r.usesNativeMessages() {
		r.nativeHeaders(upReq.Header, req.Header)
	} else {
		r.applyUpstreamHeaders(upReq.Header, false)
	}
	upReq.Header.Set("Accept", "application/json")
	resp, err := r.client.Do(upReq)
	if err != nil {
		writeAnthropicErr(w, http.StatusFailedDependency, "connection_failed", "connection_failed: "+err.Error())
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (r *directAnthropicRelay) handleMessages(w http.ResponseWriter, req *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(req.Body, 32<<20))
	if err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	if r.usesNativeMessages() {
		r.forwardNativeAnthropic(w, req, rawBody)
		return
	}
	r.translateViaOpenAIChatV1(w, req.Context(), rawBody)
}

// sanitizeForgedThinkingSignaturesForNativeAnthropic strips non-cryptographic placeholder signatures
// (`direct_oai`, `vtl_oai_thinking_sig`) if a turn translated from OpenAI is later replayed to native Anthropic.
func sanitizeForgedThinkingSignaturesForNativeAnthropic(rawBody []byte) []byte {
	if !bytes.Contains(rawBody, []byte("direct_oai")) && !bytes.Contains(rawBody, []byte(oaiSyntheticThinkingSig)) {
		return rawBody
	}
	var doc map[string]any
	if json.Unmarshal(rawBody, &doc) != nil {
		return rawBody
	}
	msgs, ok := doc["messages"].([]any)
	if !ok {
		return rawBody
	}
	changed := false
	for _, rawMsg := range msgs {
		m, ok := rawMsg.(map[string]any)
		if !ok {
			continue
		}
		arr, ok := m["content"].([]any)
		if !ok {
			continue
		}
		var filtered []any
		for _, item := range arr {
			blk, ok := item.(map[string]any)
			if !ok {
				filtered = append(filtered, item)
				continue
			}
			if blk["type"] == "thinking" {
				sig, _ := blk["signature"].(string)
				if sig == "direct_oai" || sig == oaiSyntheticThinkingSig {
					changed = true
					continue
				}
			}
			filtered = append(filtered, item)
		}
		if len(filtered) == 0 {
			filtered = []any{map[string]any{"type": "text", "text": "..."}}
		}
		m["content"] = filtered
	}
	if !changed {
		return rawBody
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return rawBody
	}
	return out
}

func (r *directAnthropicRelay) forwardNativeAnthropic(w http.ResponseWriter, req *http.Request, rawBody []byte) {
	targetURL := r.nativeURL(req, false)
	if strings.TrimSpace(targetURL) == "" {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", "empty upstream anthropic URL")
		return
	}
	sanitized := sanitizeForgedThinkingSignaturesForNativeAnthropic(rawBody)
	upReq, err := http.NewRequestWithContext(req.Context(), http.MethodPost, targetURL, bytes.NewReader(sanitized))
	if err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	r.nativeHeaders(upReq.Header, req.Header)
	resp, err := r.client.Do(upReq)
	if err != nil {
		writeAnthropicErr(w, http.StatusFailedDependency, "connection_failed", "connection_failed: "+err.Error())
		return
	}
	defer resp.Body.Close()
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 16*1024)
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rErr != nil {
			break
		}
	}
}
