package bridge

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClaudeDirectNativeByDefault(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"", "/v1/messages"}, {"/v1", "/v1/messages"}, {"/v1/message", "/v1/messages"}, {"/v1/messages", "/v1/messages"},
		{"/anthropic", "/anthropic/v1/messages"}, {"/v1/messages?tenant=foo", "/v1/messages"},
		{"/my/messages#", "/my/messages"}, {"/proxy/v1/", "/proxy/v1/messages"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			body := `{"model":"claude-test","max_tokens":100,"messages":[{"role":"user","content":"test"}],"stream":true}`
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.want && r.URL.Path != tc.want+"/count_tokens" {
					t.Errorf("got unexpected %s", r.URL.Path)
				}
				if r.Header.Get("X-Api-Key") != "fixture-key" || r.Header.Get("Authorization") != "Bearer fixture-key" || r.Header.Get("anthropic-beta") != "qa" || r.Header.Get("anthropic-version") != "2023-06-01" {
					t.Error("missing native headers")
				}
				if r.UserAgent() != "claude-cli/fixture" || r.Header.Get("x-app") != "cli" {
					t.Error("CLI identity lost")
				}
				if strings.Contains(tc.raw, "tenant") && r.URL.Query().Get("tenant") != "foo" {
					t.Error("lost query")
				}
				data, _ := io.ReadAll(r.Body)
				if string(data) != body {
					t.Error("changed Anthropic body")
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"ok":true}`)
			}))
			defer origin.Close()
			relay, e := startDirectAnthropicRelay(origin.URL+tc.raw, "fixture-key", "")
			if e != nil {
				t.Fatal(e)
			}
			defer relay.Close()
			for _, suffix := range []string{"", "/count_tokens"} {
				req, _ := http.NewRequest("POST", relay.BaseURL()+"/v1/messages"+suffix+"?beta=true", strings.NewReader(body))
				req.Header.Set("User-Agent", "claude-cli/fixture")
				req.Header.Set("x-app", "cli")
				req.Header.Set("anthropic-beta", "qa")
				res, e := http.DefaultClient.Do(req)
				if e != nil {
					t.Fatal(e)
				}
				b, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if res.StatusCode != 200 || string(b) != `{"ok":true}` {
					t.Fatalf("native response not preserved (%d)", res.StatusCode)
				}
			}
		})
	}
}
