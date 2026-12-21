package bridge

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDirectAnthropicRelayForwardsClaudeClientIdentity pins the fix for gateways that only serve
// Claude Code clients (HTTP 503 "No available accounts: this group only allows Claude Code clients"):
// the relay re-issues the CLI's request, so it must carry the CLI's own identity headers and query
// string upstream instead of Go's `Go-http-client/1.1` default.
func TestDirectAnthropicRelayForwardsClaudeClientIdentity(t *testing.T) {
	type upstreamHit struct {
		path  string
		query string
		hdr   http.Header
	}
	hits := make(chan upstreamHit, 4)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- upstreamHit{path: r.URL.Path, query: r.URL.RawQuery, hdr: r.Header.Clone()}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			_, _ = w.Write([]byte(`{"input_tokens":7}`))
			return
		}
		_, _ = w.Write([]byte(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
	}))
	defer upstream.Close()

	relay, err := startDirectAnthropicRelay(upstream.URL+"/v1/messages", "sk-test", "")
	if err != nil {
		t.Fatalf("startDirectAnthropicRelay: %v", err)
	}
	defer relay.Close()

	newReq := func(path string) *http.Request {
		req, rErr := http.NewRequest(http.MethodPost, relay.BaseURL()+path, strings.NewReader(
			`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`))
		if rErr != nil {
			t.Fatalf("build request: %v", rErr)
		}
		req.Header.Set("Content-Type", "application/json")
		// Exactly what claude 2.1.353 sends to its ANTHROPIC_BASE_URL.
		req.Header.Set("User-Agent", "claude-cli/2.1.353 (external, sdk-cli)")
		req.Header.Set("x-app", "cli")
		req.Header.Set("x-claude-code-session-id", "sess-1")
		req.Header.Set("anthropic-beta", "claude-code-20250219,interleaved-thinking-2025-05-14")
		req.Header.Set("anthropic-dangerous-direct-browser-access", "true")
		req.Header.Set("x-stainless-lang", "js")
		req.Header.Set("x-stainless-timeout", "600")
		return req
	}

	assertIdentity := func(label string, got upstreamHit) {
		t.Helper()
		if got.hdr.Get("User-Agent") != "claude-cli/2.1.353 (external, sdk-cli)" {
			t.Errorf("%s: upstream User-Agent = %q, want the CLI's own", label, got.hdr.Get("User-Agent"))
		}
		if got.hdr.Get("X-App") != "cli" {
			t.Errorf("%s: upstream X-App = %q, want cli", label, got.hdr.Get("X-App"))
		}
		if got.hdr.Get("Anthropic-Beta") != "claude-code-20250219,interleaved-thinking-2025-05-14" {
			t.Errorf("%s: upstream anthropic-beta = %q, want the CLI's list", label, got.hdr.Get("Anthropic-Beta"))
		}
		if got.hdr.Get("X-Stainless-Lang") != "js" || got.hdr.Get("X-Stainless-Timeout") != "600" {
			t.Errorf("%s: upstream x-stainless-* = lang %q timeout %q, want the CLI's client fingerprint",
				label, got.hdr.Get("X-Stainless-Lang"), got.hdr.Get("X-Stainless-Timeout"))
		}
		if got.hdr.Get("X-Api-Key") != "sk-test" {
			t.Errorf("%s: upstream x-api-key = %q, want the configured direct key", label, got.hdr.Get("X-Api-Key"))
		}
		if got.hdr.Get("Anthropic-Version") == "" {
			t.Errorf("%s: upstream anthropic-version missing", label)
		}
	}

	// /v1/messages: identity + the CLI's ?beta=true query reach the upstream.
	resp, err := http.DefaultClient.Do(newReq("/v1/messages?beta=true"))
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	msgHit := <-hits
	if msgHit.path != "/v1/messages" || msgHit.query != "beta=true" {
		t.Errorf("upstream got %s?%s, want /v1/messages?beta=true", msgHit.path, msgHit.query)
	}
	assertIdentity("/v1/messages", msgHit)

	// count_tokens: same identity, path suffix preserved on top of the query.
	resp2, err := http.DefaultClient.Do(newReq("/v1/messages/count_tokens?beta=true"))
	if err != nil {
		t.Fatalf("POST /v1/messages/count_tokens: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)
	_ = resp2.Body.Close()
	countHit := <-hits
	if countHit.path != "/v1/messages/count_tokens" || countHit.query != "beta=true" {
		t.Errorf("upstream got %s?%s, want /v1/messages/count_tokens?beta=true", countHit.path, countHit.query)
	}
	assertIdentity("/v1/messages/count_tokens", countHit)
}

// TestDirectAnthropicRelayIdentityKeepsUserHeaders pins the precedence: a header the user configured
// on the direct endpoint still overrides the forwarded CLI identity.
func TestDirectAnthropicRelayIdentityKeepsUserHeaders(t *testing.T) {
	var gotUA, gotApp string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotApp = r.Header.Get("X-App")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
	}))
	defer upstream.Close()

	relay, err := startDirectAnthropicRelay(upstream.URL+"/v1/messages", "sk-test", `{"User-Agent":"custom-agent/9.9 (external, cli)"}`)
	if err != nil {
		t.Fatalf("startDirectAnthropicRelay: %v", err)
	}
	defer relay.Close()

	req, err := http.NewRequest(http.MethodPost, relay.BaseURL()+"/v1/messages", strings.NewReader(
		`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "claude-cli/2.1.353 (external, sdk-cli)")
	req.Header.Set("x-app", "cli")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if gotUA != "custom-agent/9.9 (external, cli)" {
		t.Errorf("upstream User-Agent = %q, want the user-configured override to win", gotUA)
	}
	if gotApp != "cli" {
		t.Errorf("upstream X-App = %q, want cli forwarded when the user configured no override", gotApp)
	}
}
