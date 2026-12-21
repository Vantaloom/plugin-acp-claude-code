package bridge

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDirectAnthropicRelayStripReasoningRetryAndSignatureDelta(t *testing.T) {
	var attempts atomic.Int32
	upstreamOAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if n == 1 {
			if !bytes.Contains(raw, []byte("reasoning_content")) {
				t.Errorf("expected attempt 1 to include historical reasoning_content")
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Extra inputs are not permitted: reasoning_content, extra_forbidden"}}`))
			return
		}
		if bytes.Contains(raw, []byte("reasoning_content")) || bytes.Contains(raw, []byte("reasoning_effort")) {
			t.Errorf("attempt 2 must strip BOTH reasoning_effort AND historical reasoning_content, got %s", string(raw))
		}
		if bytes.Contains(raw, []byte("direct_oai")) || bytes.Contains(raw, []byte(oaiSyntheticThinkingSig)) {
			t.Errorf("must never forward synthetic Anthropic thinking signatures to OpenAI, got %s", string(raw))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"model\":\"gpt-test\",\"choices\":[{\"delta\":{\"reasoning_content\":\"step 1\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"model\":\"gpt-test\",\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer upstreamOAI.Close()

	relay, err := startDirectAnthropicRelay(upstreamOAI.URL+"/v1/chat/completions", "sk-test", "")
	if err != nil {
		t.Fatalf("startDirectAnthropicRelay: %v", err)
	}
	defer relay.Close()

	// 1. Verify count_tokens excludes base64 image payload from bytes/4 inflation on OpenAI upstreams
	hugeB64 := strings.Repeat("A", 400_000)
	countReqBody, _ := json.Marshal(map[string]any{
		"model": "gpt-test",
		"messages": []map[string]any{{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": "Inspect screenshot"},
				{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": hugeB64}},
			},
		}},
	})
	cResp, err := http.Post(relay.BaseURL()+"/v1/messages/count_tokens", "application/json", bytes.NewReader(countReqBody))
	if err != nil {
		t.Fatalf("POST count_tokens: %v", err)
	}
	defer cResp.Body.Close()
	var cParsed struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.NewDecoder(cResp.Body).Decode(&cParsed); err != nil {
		t.Fatalf("decode count_tokens: %v", err)
	}
	if cParsed.InputTokens > 5000 {
		t.Fatalf("expected base64 image blob excluded from bytes/4 inflation (<=5000), got %d", cParsed.InputTokens)
	}

	// 2. Verify stripReasoning retry + signature_delta emission
	msgReqBody, _ := json.Marshal(map[string]any{
		"model":  "gpt-test",
		"stream": true,
		"thinking": map[string]any{
			"type":          "enabled",
			"budget_tokens": 16000,
		},
		"messages": []map[string]any{
			{"role": "user", "content": "Hello"},
			{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "thinking", "thinking": "prior thought", "signature": oaiSyntheticThinkingSig},
					{"type": "text", "text": "Hi!"},
				},
			},
			{"role": "user", "content": "Follow up"},
		},
	})
	mResp, err := http.Post(relay.BaseURL()+"/v1/messages", "application/json", bytes.NewReader(msgReqBody))
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer mResp.Body.Close()
	sseBytes, _ := io.ReadAll(mResp.Body)
	sseStr := string(sseBytes)
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts (400 -> retry with stripped historical reasoning_content), got %d", attempts.Load())
	}
	if !strings.Contains(sseStr, `"signature_delta"`) {
		t.Fatalf("expected signature_delta in streamed thinking block, got:\n%s", sseStr)
	}
}

func TestDirectAnthropicRelayForwardsNativeCountTokens(t *testing.T) {
	var hitUpstreamCount atomic.Bool
	upstreamAnth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/messages/count_tokens") {
			hitUpstreamCount.Store(true)
			raw, _ := io.ReadAll(r.Body)
			if bytes.Contains(raw, []byte("direct_oai")) {
				t.Errorf("expected forged signature stripped before forwarding to native Anthropic")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"input_tokens":42}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstreamAnth.Close()

	relay, err := startDirectAnthropicRelay(upstreamAnth.URL+"/anthropic", "sk-ant-test", "")
	if err != nil {
		t.Fatalf("startDirectAnthropicRelay: %v", err)
	}
	defer relay.Close()

	reqBody := `{"model":"claude-sonnet-4-5","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"direct_oai"},{"type":"text","text":"hi"}]},{"role":"user","content":"count"}]}`
	resp, err := http.Post(relay.BaseURL()+"/v1/messages/count_tokens", "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("POST count_tokens: %v", err)
	}
	defer resp.Body.Close()
	var parsed struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		t.Fatalf("decode count_tokens: %v", err)
	}
	if !hitUpstreamCount.Load() || parsed.InputTokens != 42 {
		t.Fatalf("expected count_tokens forwarded to native Anthropic upstream (42), hit=%v got=%d", hitUpstreamCount.Load(), parsed.InputTokens)
	}
}
