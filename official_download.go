package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// Claude Code's release packages (L42, B1: the download table lives in the adapter; the host only fetches and unpacks):
//   - official: Anthropic's release host, the same one its install.sh / install.ps1 use — `<base>/<stable|latest>` names
//     the version, `<base>/<version>/manifest.json` gives each platform's SHA-256, `<base>/<version>/<platform>/claude[.exe]`
//     is the single native binary. Its own `claude install` step (which edits the user's ~/.local/bin and shell) is not run.
//   - npm (L54 ④): the native platform package `@anthropic-ai/claude-code-<platform>` (its tarball holds
//     `package/claude[.exe]`) from npmmirror / Tencent Cloud / Huawei Cloud / the official registry; the version from the
//     meta package's dist-tags (stable / latest), the sha512 trusted through npm's registry signature.

var claudeReleaseBase = "https://downloads.claude.ai/claude-code-releases"

var claudeInstallSources = append([]adapterkit.InstallSource{
	{ID: adapterkit.SourceOfficial, Channels: []string{"stable", "latest"}, DefaultChannel: "stable", SupportsVersionPin: true},
}, adapterkit.NpmInstallSources([]string{"stable", "latest"}, "stable")...)

// linuxUsesMusl reports a musl libc (Alpine and friends), as the official installer checks it.
var linuxUsesMusl = func() bool {
	for _, p := range []string{"/lib/libc.musl-x86_64.so.1", "/lib/libc.musl-aarch64.so.1"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// claudePlatform is the release platform name ("" = no official build).
func claudePlatform(goos, goarch string) string {
	arch := ""
	switch goarch {
	case "amd64":
		arch = "x64"
	case "arm64":
		arch = "arm64"
	default:
		return ""
	}
	switch goos {
	case "windows":
		return "win32-" + arch
	case "darwin":
		return "darwin-" + arch
	case "linux":
		if linuxUsesMusl() {
			return "linux-" + arch + "-musl"
		}
		return "linux-" + arch
	default:
		return ""
	}
}

func claudeBinaryName(goos string) string {
	if goos == "windows" {
		return "claude.exe"
	}
	return "claude"
}

func resolveClaudeDownload(ctx context.Context, q adapterkit.ResolvedQuery, client *http.Client) (*acphostv1.AcpAdapterServiceResolveDownloadResponse, error) {
	platform := claudePlatform(q.Goos, q.Goarch)
	if platform == "" {
		return &acphostv1.AcpAdapterServiceResolveDownloadResponse{
			Notes: fmt.Sprintf("Claude Code 没有 %s/%s 的官方发布包，请手动指定可执行文件路径。", q.Goos, q.Goarch),
		}, nil
	}
	if reg, ok := adapterkit.NpmRegistryOf(q.Source); ok {
		return resolveClaudeNpm(ctx, q, reg, platform, client)
	}
	return resolveClaudeOfficial(ctx, q, platform, client)
}

func resolveClaudeOfficial(ctx context.Context, q adapterkit.ResolvedQuery, platform string, client *http.Client) (*acphostv1.AcpAdapterServiceResolveDownloadResponse, error) {
	version := q.Version
	if version == "" {
		body, err := adapterkit.GetMetadata(ctx, client, claudeReleaseBase+"/"+q.Channel, "")
		if err != nil {
			return nil, fmt.Errorf("查 Claude Code %s 渠道的版本: %w", q.Channel, err)
		}
		version = adapterkit.ParseVersion(strings.TrimSpace(string(body)))
		if version == "" {
			return nil, fmt.Errorf("Claude Code %s 渠道没给出版本号: %q", q.Channel, strings.TrimSpace(string(body)))
		}
	}
	body, err := adapterkit.GetMetadata(ctx, client, claudeReleaseBase+"/"+version+"/manifest.json", "application/json")
	if err != nil {
		if errors.Is(err, adapterkit.ErrNotFound) {
			return nil, fmt.Errorf("Claude Code 没有 %s 这个版本", version)
		}
		return nil, fmt.Errorf("读 Claude Code %s 的清单: %w", version, err)
	}
	sum, err := claudeManifestChecksum(body, platform)
	if err != nil {
		return nil, fmt.Errorf("Claude Code %s: %w", version, err)
	}
	bin := claudeBinaryName(q.Goos)
	return &acphostv1.AcpAdapterServiceResolveDownloadResponse{
		DownloadUrl:       claudeReleaseBase + "/" + version + "/" + platform + "/" + bin,
		SuggestedFilename: strings.Replace(bin, "claude", "claude-"+version+"-"+platform, 1),
		ExpectedSha256:    sum,
		Version:           version,
		ArchiveFormat:     "raw",
		BinarySubpath:     bin,
		Notes:             "Claude Code 官方发布包 " + version + "（" + q.Channel + "）",
	}, nil
}

// claudeManifestChecksum is the platform's SHA-256 in a release manifest (`platforms.<platform>.checksum`).
func claudeManifestChecksum(body []byte, platform string) (string, error) {
	var manifest struct {
		Platforms map[string]struct {
			Checksum string `json:"checksum"`
		} `json:"platforms"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		return "", fmt.Errorf("清单解析失败: %w", err)
	}
	entry, ok := manifest.Platforms[platform]
	if !ok {
		return "", fmt.Errorf("清单里没有平台 %s", platform)
	}
	sum := strings.ToLower(strings.TrimSpace(entry.Checksum))
	if len(sum) != 64 || strings.Trim(sum, "0123456789abcdef") != "" {
		return "", fmt.Errorf("清单给 %s 的校验值不是 SHA-256（%q）", platform, entry.Checksum)
	}
	return sum, nil
}

func resolveClaudeNpm(ctx context.Context, q adapterkit.ResolvedQuery, reg adapterkit.NpmRegistry, platform string, client *http.Client) (*acphostv1.AcpAdapterServiceResolveDownloadResponse, error) {
	version := q.Version
	if version == "" {
		v, err := adapterkit.FetchNpmDistTag(ctx, client, reg, "@anthropic-ai/claude-code", q.Channel)
		if err != nil {
			return nil, err
		}
		version = v
	}
	pkg := "@anthropic-ai/claude-code-" + platform
	dist, err := adapterkit.FetchNpmDist(ctx, client, reg, pkg, version)
	if err != nil {
		return nil, err
	}
	return &acphostv1.AcpAdapterServiceResolveDownloadResponse{
		DownloadUrl:       dist.TarballURL,
		SuggestedFilename: "claude-code-" + platform + "-" + version + ".tgz",
		ExpectedSha256:    dist.SHA512,
		Version:           version,
		ArchiveFormat:     "tar.gz",
		BinarySubpath:     "package/" + claudeBinaryName(q.Goos),
		Notes:             "Claude Code npm 原生包 " + version + "（" + reg.Name + "，校验值有 npm 官方签名）",
	}, nil
}
