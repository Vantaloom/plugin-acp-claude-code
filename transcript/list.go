package transcript

// The agent's own Claude Code sessions for 「导入已有会话」(L45): `<config>/projects/<project>/<id>.jsonl`, read only.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// ConfigDir is where an agent's Claude Code keeps its sessions: CLAUDE_CONFIG_DIR from the agent's own environment
// variables, else this process's, else ~/.claude.
func ConfigDir(ov *acphostv1.RuntimeOverrideConfig) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		if v := adapterkit.OverrideEnvOr(ov, "CLAUDE_CONFIG_DIR", ""); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("find the home folder: %v", err)
	}
	return adapterkit.OverrideEnvOr(ov, "CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude")), nil
}

// ProjectsDir is the session store under a config dir.
func ProjectsDir(configDir string) string { return filepath.Join(configDir, "projects") }

// StoreDir is the session store 「导入已有会话」 reads for an agent: the folder chosen in the import dialog (L54; a
// config folder counts as its `projects`), else `projects` under ConfigDir.
func StoreDir(ov *acphostv1.RuntimeOverrideConfig) (string, error) {
	if dir, set, err := adapterkit.SessionStoreOverride(ov, "projects"); set || err != nil {
		return dir, err
	}
	cfg, err := ConfigDir(ov)
	if err != nil {
		return "", err
	}
	return ProjectsDir(cfg), nil
}

// SessionFiles lists `<projects>/<project>/<id>.jsonl`. A session's sub-agents live in `<project>/<id>/subagents/`
// and are not sessions of their own, so only the first level under each project counts.
func SessionFiles(projectsDir string) ([]adapterkit.SessionFile, error) {
	projects, err := os.ReadDir(projectsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []adapterkit.SessionFile
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		dir := filepath.Join(projectsDir, p.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		for _, f := range files {
			if f.IsDir() || !strings.EqualFold(filepath.Ext(f.Name()), ".jsonl") {
				continue
			}
			sf, ok, err := adapterkit.StatSessionFile(filepath.Join(dir, f.Name()))
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, sf)
			}
		}
	}
	return out, nil
}

// peekWindow bounds what a list row reads: the head (folder, first prompt) and the tail (the CLI re-appends its title
// lines, so the newest is always near the end).
const peekWindow = 256 << 10

// PeekSession reads a session's list row: id (the file name), title, folder. A file with no prompt and no title line is
// hidden (the CLI leaves those behind when a session is opened and closed without a message).
func PeekSession(path string) (adapterkit.SessionPeek, error) {
	f, err := os.Open(path)
	if err != nil {
		return adapterkit.SessionPeek{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return adapterkit.SessionPeek{}, err
	}
	peek := adapterkit.SessionPeek{ID: strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))}
	var t titles
	var firstPrompt promptTitle

	br := bufio.NewReaderSize(f, 64<<10)
	var read int64
	for read < peekWindow {
		line, rErr := br.ReadBytes('\n')
		read += int64(len(line))
		peekLine(line, &peek, &t, &firstPrompt)
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return adapterkit.SessionPeek{}, rErr
		}
	}
	if st.Size() > read {
		start := max(read, st.Size()-peekWindow)
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return adapterkit.SessionPeek{}, err
		}
		tail := bufio.NewReaderSize(f, 64<<10)
		if start > read {
			if _, err := tail.ReadBytes('\n'); err != nil && err != io.EOF {
				return adapterkit.SessionPeek{}, err
			}
		}
		for {
			line, rErr := tail.ReadBytes('\n')
			var r row
			if wanted(line) && json.Unmarshal(bytes.TrimSpace(line), &r) == nil {
				t.take(&r)
			}
			if rErr == io.EOF {
				break
			}
			if rErr != nil {
				return adapterkit.SessionPeek{}, rErr
			}
		}
	}
	peek.Title = t.best()
	if peek.Title == "" {
		peek.Title = adapterkit.ShortTitle(firstPrompt.best(), 80)
	}
	peek.Hidden = peek.Title == ""
	return peek, nil
}

func peekLine(line []byte, peek *adapterkit.SessionPeek, t *titles, firstPrompt *promptTitle) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || !wanted(line) {
		return
	}
	var r row
	if json.Unmarshal(line, &r) != nil || t.take(&r) {
		return
	}
	if peek.Cwd == "" && strings.TrimSpace(r.Cwd) != "" && !r.IsSidechain {
		peek.Cwd = strings.TrimSpace(r.Cwd)
	}
	if firstPrompt.prompt == "" && r.Type == "user" && !r.skipped() {
		if kind, text, _, _ := classifyUser(&r); kind == userPrompt {
			firstPrompt.offer(text)
		}
	}
}

// FindSessionByID finds a session file by its id under the projects dir.
func FindSessionByID(projectsDir, sessionID string) (string, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return "", errors.New("session id is required")
	}
	files, err := SessionFiles(projectsDir)
	if err != nil {
		return "", err
	}
	for _, f := range files {
		if strings.TrimSuffix(filepath.Base(f.Path), filepath.Ext(f.Path)) == id {
			return f.Path, nil
		}
	}
	return "", fmt.Errorf("no Claude Code session %s under %s", id, projectsDir)
}
