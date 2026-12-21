// The direct relay re-issues the Claude Code CLI's own requests from Go, so by default the upstream
// only ever sees Go's http.Client identity: `User-Agent: Go-http-client/1.1`, no `x-app`, no
// `x-stainless-*`, and no query string. Gateways that restrict a group to Claude Code clients (e.g.
// "No available accounts: this group only allows Claude Code clients" with HTTP 503) therefore reject
// every turn even though the caller really is the official CLI. These helpers carry the caller's
// client identity across the relay instead of inventing new headers.
package bridge

import (
	"net/http"
	"net/url"
	"strings"
)

// claudeClientIdentityHeaders are the headers the CLI sends to identify itself. `anthropic-beta` is
// included: the `claude-code-*` beta tokens are part of that identity, and some gateways check them.
var claudeClientIdentityHeaders = []string{
	"User-Agent",
	"X-App",
	"X-Claude-Code-Session-Id",
	"Anthropic-Beta",
	"Anthropic-Version",
	"Anthropic-Dangerous-Direct-Browser-Access",
	"Accept",
	"Accept-Language",
}

// claudeStainlessHeaderPrefix carries the CLI's HTTP client fingerprint
// (lang / runtime / os / package-version / retry-count / timeout).
const claudeStainlessHeaderPrefix = "x-stainless-"

// forwardClaudeClientIdentity copies the caller's client-identity headers onto the upstream request.
// Call it BEFORE applyUpstreamHeaders so a header the user configured explicitly still wins.
func forwardClaudeClientIdentity(dst http.Header, src http.Header) {
	if dst == nil {
		return
	}
	for _, name := range claudeClientIdentityHeaders {
		if v := src.Get(name); v != "" {
			dst.Set(name, v)
		}
	}
	for name, vals := range src {
		if len(vals) == 0 || !strings.HasPrefix(strings.ToLower(name), claudeStainlessHeaderPrefix) {
			continue
		}
		dst.Set(name, vals[0])
	}
}

// forwardQuery keeps the CLI's query string (`?beta=true`), which some gateways require before they
// treat a request as Claude Code traffic. A query already present in the configured base URL wins.
func forwardQuery(target string, src *http.Request) string {
	if src == nil || src.URL == nil || src.URL.RawQuery == "" {
		return target
	}
	u, err := url.Parse(target)
	if err != nil {
		return target
	}
	if u.RawQuery == "" {
		u.RawQuery = src.URL.RawQuery
		return u.String()
	}
	// Preserve configured query bytes and give configured keys precedence.
	existing := u.Query()
	extra := src.URL.Query()
	for key := range existing {
		extra.Del(key)
	}
	if encoded := extra.Encode(); encoded != "" {
		u.RawQuery += "&" + encoded
	}
	return u.String()
}
