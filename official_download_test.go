package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vantaloom.dev/sdk/go/acp/adapterkit"
)

func claudeQuery(goos, goarch, source, channel, version string) adapterkit.ResolvedQuery {
	return adapterkit.ResolvedQuery{DownloadQuery: adapterkit.DownloadQuery{Goos: goos, Goarch: goarch, Source: source, Channel: channel, Version: version}}
}

// Real npm metadata of @anthropic-ai/claude-code-win32-x64@2.1.348 (integrity and npm's registry signature, copied
// 2026-12-16), so the built-in npm key verifies it offline.
const claudeNpmDoc = `{"name":"@anthropic-ai/claude-code-win32-x64","version":"2.1.348","dist":{` +
	`"integrity":"sha512-noGrZBB6olZ9wU5EFlxPm0qTivBCdvYiVfl3xVW6zHsdcSjz83R8w5JB/5kfcyaRCjke+/hg5VBCWO0/UyLkmg==",` +
	`"signatures":[{"keyid":"SHA256:DhQ8wR5APBvFHLF/+Tc+AYvPOdTpcIDqOhxsBHRwC7U","sig":"MEYCIQCUj2Gu5Kxm+tGa2Yd9Z4coHh7zsNTMEd2PckNmIiBiLQIhAJ9in54Rr9SQaCAz5c6vRvowUCAGgUZEh/cE7vRlTz4t"}]}}`

// claudeReleaseServer fakes Anthropic's release host under /rel and, under /reg/<source id>, every npm registry.
func claudeReleaseServer(t *testing.T, sum string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/reg/") {
			rest := strings.TrimPrefix(p, "/reg/")
			switch rest[strings.Index(rest, "/"):] {
			case "/-/package/@anthropic-ai/claude-code/dist-tags":
				_, _ = w.Write([]byte(`{"stable":"2.1.345","latest":"2.1.348"}`))
			case "/@anthropic-ai/claude-code-win32-x64/2.1.348":
				_, _ = w.Write([]byte(claudeNpmDoc))
			case "/@anthropic-ai/claude-code-win32-x64/2.1.345":
				// a version whose metadata lost npm's signature on the way (a broken or tampered mirror)
				_, _ = w.Write([]byte(strings.Replace(strings.Replace(claudeNpmDoc, "2.1.348", "2.1.345", 1), `"signatures"`, `"unsigned"`, 1)))
			default:
				http.NotFound(w, r)
			}
			return
		}
		switch p {
		case "/rel/stable":
			_, _ = w.Write([]byte("2.1.345\n"))
		case "/rel/latest":
			_, _ = w.Write([]byte("2.1.348"))
		case "/rel/2.1.345/manifest.json", "/rel/2.1.348/manifest.json":
			_, _ = w.Write([]byte(`{"version":"x","platforms":{"win32-x64":{"checksum":"` + sum + `","size":1},"linux-arm64-musl":{"checksum":"` + sum + `"},"darwin-arm64":{"checksum":"short"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	oldBase, oldMusl := claudeReleaseBase, linuxUsesMusl
	claudeReleaseBase = srv.URL + "/rel"
	oldRegs := append([]adapterkit.NpmRegistry(nil), adapterkit.NpmRegistries...)
	for i := range adapterkit.NpmRegistries {
		adapterkit.NpmRegistries[i].Base = srv.URL + "/reg/" + adapterkit.NpmRegistries[i].SourceID
	}
	t.Cleanup(func() {
		claudeReleaseBase, linuxUsesMusl = oldBase, oldMusl
		copy(adapterkit.NpmRegistries, oldRegs)
	})
	return srv
}

// L42: Claude Code's package comes from Anthropic's release host by channel (stable by default) with the manifest's
// SHA-256.
func TestClaudeDownloadOfficial(t *testing.T) {
	sum := strings.Repeat("d1", 32)
	srv := claudeReleaseServer(t, sum)
	ctx := context.Background()

	res, err := resolveClaudeDownload(ctx, claudeQuery("windows", "amd64", adapterkit.SourceOfficial, "stable", ""), srv.Client())
	if err != nil || res.GetDownloadUrl() != srv.URL+"/rel/2.1.345/win32-x64/claude.exe" || res.GetExpectedSha256() != sum ||
		res.GetVersion() != "2.1.345" || res.GetArchiveFormat() != "raw" || res.GetBinarySubpath() != "claude.exe" {
		t.Fatalf("official stable: %+v %v", res, err)
	}
	linuxUsesMusl = func() bool { return true }
	res, err = resolveClaudeDownload(ctx, claudeQuery("linux", "arm64", adapterkit.SourceOfficial, "latest", ""), srv.Client())
	if err != nil || !strings.HasSuffix(res.GetDownloadUrl(), "/2.1.348/linux-arm64-musl/claude") || res.GetBinarySubpath() != "claude" {
		t.Fatalf("musl latest: %+v %v", res, err)
	}
	if _, err := resolveClaudeDownload(ctx, claudeQuery("darwin", "arm64", adapterkit.SourceOfficial, "stable", ""), srv.Client()); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("a malformed checksum must be refused: %v", err)
	}
	if _, err := resolveClaudeDownload(ctx, claudeQuery("darwin", "amd64", adapterkit.SourceOfficial, "stable", ""), srv.Client()); err == nil || !strings.Contains(err.Error(), "darwin-x64") {
		t.Fatalf("a platform missing from the manifest must be named: %v", err)
	}
	if _, err := resolveClaudeDownload(ctx, claudeQuery("windows", "amd64", adapterkit.SourceOfficial, "stable", "2.0.0"), srv.Client()); err == nil || !strings.Contains(err.Error(), "2.0.0") {
		t.Fatalf("a missing pinned version must be named: %v", err)
	}
	if res, err := resolveClaudeDownload(ctx, claudeQuery("freebsd", "amd64", adapterkit.SourceOfficial, "stable", ""), srv.Client()); err != nil || res.GetDownloadUrl() != "" || res.GetNotes() == "" {
		t.Fatalf("unsupported platform: %+v %v", res, err)
	}
}

// L54 ④: the native npm package from each npm registry (npmmirror, Tencent, Huawei, official), with the sha512 npm
// signed; metadata without npm's signature is refused, naming the registry.
func TestClaudeDownloadFromEveryNpmRegistry(t *testing.T) {
	srv := claudeReleaseServer(t, strings.Repeat("d1", 32))
	ctx := context.Background()
	for _, src := range []string{adapterkit.SourceNpmMirror, adapterkit.SourceNpmTencent, adapterkit.SourceNpmHuawei, adapterkit.SourceNpmOfficial} {
		res, err := resolveClaudeDownload(ctx, claudeQuery("windows", "amd64", src, "latest", ""), srv.Client())
		want := srv.URL + "/reg/" + src + "/@anthropic-ai/claude-code-win32-x64/-/claude-code-win32-x64-2.1.348.tgz"
		if err != nil || res.GetDownloadUrl() != want || res.GetVersion() != "2.1.348" || res.GetBinarySubpath() != "package/claude.exe" ||
			res.GetArchiveFormat() != "tar.gz" || !strings.HasPrefix(res.GetExpectedSha256(), "sha512:") {
			t.Fatalf("%s: %+v %v", src, res, err)
		}
	}
	_, err := resolveClaudeDownload(ctx, claudeQuery("windows", "amd64", adapterkit.SourceNpmTencent, "stable", ""), srv.Client())
	if err == nil || !strings.Contains(err.Error(), "腾讯云") || !strings.Contains(err.Error(), "没有 npm 官方签名") {
		t.Fatalf("unsigned metadata must be refused, naming the registry: %v", err)
	}
}
