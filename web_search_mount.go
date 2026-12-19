package main

import (
	"net/url"
	"strings"
)

// Who searches the web and reads pages for Claude Code, per connection mode (H11,
// docs/research/v3-roadmap-2026-12/H-batch-2026-12-11-should.md). Claude Code has both jobs natively: WebSearch (a
// separate request carrying Anthropic's server tool web_search_20250305) and WebFetch (fetched locally, summarized by
// the small model).
//
//   - official subscription: its own tools, nothing of the web search plugin's;
//   - gateway: its own tools — the gateway fulfils the server tool through the web search plugin, WebFetch works on
//     any model — so the plugin's two tools are left off the mount (one tool per job);
//   - direct endpoint: WebFetch works anywhere, WebSearch only on Anthropic's own API. On any other endpoint it is
//     switched off (--disallowedTools WebSearch) and the plugin's search tool mounted instead.

const (
	pluginWebSearchTool = "vantaloom_web_search"
	pluginWebReadTool   = "vantaloom_web_read"
)

// gatewayOmittedWebTools: the plugin's tools a gateway launch leaves off the mount.
func gatewayOmittedWebTools() []string { return []string{pluginWebSearchTool, pluginWebReadTool} }

// nativeWebSearchWorks: the direct endpoint is Anthropic's own API, which runs the web_search server tool.
func nativeWebSearchWorks(directURL string) bool {
	u, err := url.Parse(strings.TrimSpace(directURL))
	return err == nil && strings.EqualFold(u.Hostname(), "api.anthropic.com")
}
