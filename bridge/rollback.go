package bridge

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

const (
	methodSessionRollback  = "session/rollback"
	nativeStateFileName    = "claude-native-state.json"
	rollbackCutoffFileName = "rollback-cutoff.json"
)

type sessionRollbackParams struct {
	SessionID       string   `json:"sessionId"`
	RoundID         string   `json:"roundId"`
	Inclusive       bool     `json:"inclusive"`
	RemainingRounds int      `json:"remainingRounds"`
	DroppedTurns    int      `json:"droppedTurns"`
	KeptRoundIDs    []string `json:"keptRoundIds,omitempty"`
}

type sessionRollbackResult struct {
	Handled bool `json:"handled"`
}

type rollbackCutoff struct {
	CutRoundID      string   `json:"cutRoundId"`
	Inclusive       bool     `json:"inclusive"`
	RemainingRounds int      `json:"remainingRounds"`
	DroppedTurns    int      `json:"droppedTurns"`
	KeptRoundIDs    []string `json:"keptRoundIds,omitempty"`
}

type claudeRoundOffset struct {
	RoundID    string `json:"roundId"`
	PreOffset  int64  `json:"preOffset"`
	PostOffset int64  `json:"postOffset"`
}

type claudeNativeState struct {
	CLISessionID string              `json:"cliSessionId"`
	ConfigDir    string              `json:"configDir,omitempty"`
	JSONLPath    string              `json:"jsonlPath,omitempty"`
	Rounds       []claudeRoundOffset `json:"rounds,omitempty"`
	UpdatedAtMs  int64               `json:"updatedAtMs"`
}

func loadClaudeNativeState(rtDir string) (*claudeNativeState, error) {
	if strings.TrimSpace(rtDir) == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(rtDir, nativeStateFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var st claudeNativeState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func saveClaudeNativeState(rtDir string, st *claudeNativeState) error {
	if strings.TrimSpace(rtDir) == "" || st == nil {
		return nil
	}
	if err := os.MkdirAll(rtDir, 0o700); err != nil {
		return err
	}
	st.UpdatedAtMs = time.Now().UnixMilli()
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	path := filepath.Join(rtDir, nativeStateFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// findClaudeSessionJSONL locates `<cfgDir>/projects/<slug>/<cliSessionID>.jsonl`.
func findClaudeSessionJSONL(cfgDir, cliSessionID string) string {
	cfgDir = strings.TrimSpace(cfgDir)
	cliSessionID = strings.TrimSpace(cliSessionID)
	if cfgDir == "" || cliSessionID == "" {
		return ""
	}
	target := cliSessionID + ".jsonl"
	projectsDir := filepath.Join(cfgDir, "projects")
	found := ""
	_ = filepath.WalkDir(projectsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			rel, rErr := filepath.Rel(projectsDir, path)
			if rErr == nil && rel != "." && strings.Count(filepath.ToSlash(rel), "/") >= 1 {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == target {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func (b *Bridge) effectiveConfigDir() string {
	home, _ := os.UserHomeDir()
	return claudeConfigDirFrom(os.Environ(), home)
}

func (b *Bridge) resolveSessionJSONLPath(s *claudeSession) (cliSID, cfgDir, jsonlPath string) {
	s.mu.Lock()
	cliSID = strings.TrimSpace(s.cliSessionID)
	if cliSID == "" {
		cliSID = strings.TrimSpace(s.resumeSessionID)
	}
	rtDir := strings.TrimSpace(s.runtimeDataDir)
	s.mu.Unlock()
	cfgDir = b.effectiveConfigDir()
	if st, err := loadClaudeNativeState(rtDir); err == nil && st != nil {
		if cliSID == "" {
			cliSID = strings.TrimSpace(st.CLISessionID)
		}
		if strings.TrimSpace(st.ConfigDir) != "" {
			cfgDir = strings.TrimSpace(st.ConfigDir)
		}
		if strings.TrimSpace(st.JSONLPath) != "" {
			if _, err := os.Stat(st.JSONLPath); err == nil {
				return cliSID, cfgDir, st.JSONLPath
			}
		}
	}
	if cliSID != "" {
		jsonlPath = findClaudeSessionJSONL(cfgDir, cliSID)
	}
	return cliSID, cfgDir, jsonlPath
}

func (b *Bridge) currentSessionFileSize(s *claudeSession) int64 {
	_, _, p := b.resolveSessionJSONLPath(s)
	if p == "" {
		return 0
	}
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return 0
	}
	return st.Size()
}

func (b *Bridge) recordRoundOffset(s *claudeSession, roundID string, preOffset int64) {
	roundID = strings.TrimSpace(roundID)
	s.mu.Lock()
	rtDir := strings.TrimSpace(s.runtimeDataDir)
	s.mu.Unlock()
	if rtDir == "" || roundID == "" {
		return
	}
	cliSID, cfgDir, jsonlPath := b.resolveSessionJSONLPath(s)
	if cliSID == "" {
		return
	}
	postOffset := preOffset
	if jsonlPath != "" {
		if info, err := os.Stat(jsonlPath); err == nil && !info.IsDir() {
			postOffset = info.Size()
		}
	}
	st, _ := loadClaudeNativeState(rtDir)
	if st == nil {
		st = &claudeNativeState{}
	}
	st.CLISessionID = cliSID
	st.ConfigDir = cfgDir
	if jsonlPath != "" {
		st.JSONLPath = jsonlPath
	}
	entry := claudeRoundOffset{
		RoundID:    roundID,
		PreOffset:  preOffset,
		PostOffset: postOffset,
	}
	replaced := false
	for i := len(st.Rounds) - 1; i >= 0; i-- {
		if st.Rounds[i].RoundID == roundID {
			st.Rounds[i] = entry
			st.Rounds = st.Rounds[:i+1]
			replaced = true
			break
		}
	}
	if !replaced {
		st.Rounds = append(st.Rounds, entry)
	}
	_ = saveClaudeNativeState(rtDir, st)
}

// applyClaudeNativeRollback truncates the native Claude `.jsonl` to the exact byte offset of the target round
// and updates `claude-native-state.json`. Returns (resumeCLISessionID, handled, err).
func applyClaudeNativeRollback(rtDir, fallbackCfgDir string, p sessionRollbackParams) (string, bool, error) {
	st, err := loadClaudeNativeState(rtDir)
	if err != nil || st == nil || strings.TrimSpace(st.CLISessionID) == "" {
		return "", false, err
	}
	cfgDir := strings.TrimSpace(st.ConfigDir)
	if cfgDir == "" {
		cfgDir = strings.TrimSpace(fallbackCfgDir)
	}
	jsonlPath := strings.TrimSpace(st.JSONLPath)
	if jsonlPath == "" {
		jsonlPath = findClaudeSessionJSONL(cfgDir, st.CLISessionID)
	} else if _, statErr := os.Stat(jsonlPath); statErr != nil {
		jsonlPath = findClaudeSessionJSONL(cfgDir, st.CLISessionID)
	}
	if jsonlPath == "" {
		return "", false, nil
	}

	targetOffset := int64(-1)
	cutIdx := -1
	rid := strings.TrimSpace(p.RoundID)
	if rid != "" {
		for i := len(st.Rounds) - 1; i >= 0; i-- {
			if st.Rounds[i].RoundID == rid {
				if p.Inclusive {
					targetOffset = st.Rounds[i].PreOffset
					cutIdx = i
				} else {
					targetOffset = st.Rounds[i].PostOffset
					cutIdx = i + 1
				}
				break
			}
		}
	}
	if targetOffset < 0 && len(p.KeptRoundIDs) > 0 {
		lastKept := strings.TrimSpace(p.KeptRoundIDs[len(p.KeptRoundIDs)-1])
		for i := len(st.Rounds) - 1; i >= 0; i-- {
			if st.Rounds[i].RoundID == lastKept {
				targetOffset = st.Rounds[i].PostOffset
				cutIdx = i + 1
				break
			}
		}
	}
	if targetOffset < 0 && p.RemainingRounds == 0 && len(p.KeptRoundIDs) == 0 {
		targetOffset = 0
		cutIdx = 0
	}
	if targetOffset < 0 {
		return "", false, nil
	}

	if targetOffset == 0 {
		_ = os.Remove(jsonlPath)
		st.Rounds = nil
		st.CLISessionID = ""
		st.JSONLPath = ""
		_ = saveClaudeNativeState(rtDir, st)
		return "", true, nil
	}

	if err := os.Truncate(jsonlPath, targetOffset); err != nil {
		return "", false, err
	}
	st.JSONLPath = jsonlPath
	if cutIdx >= 0 && cutIdx <= len(st.Rounds) {
		st.Rounds = st.Rounds[:cutIdx]
	}
	if err := saveClaudeNativeState(rtDir, st); err != nil {
		return "", false, err
	}
	return st.CLISessionID, true, nil
}

// PrepareNativeResume is called by `CustomizeLaunch` on cold start: applies any pending `rollback-cutoff.json`
// to Claude's native `.jsonl` and returns the `cliSessionID` to `--resume` natively if a non-empty `.jsonl` exists.
func PrepareNativeResume(rtDir, cfgDir string) (resumeCLISessionID string, nativeReady bool) {
	rtDir = strings.TrimSpace(rtDir)
	if rtDir == "" {
		return "", false
	}
	cutoffPath := filepath.Join(rtDir, rollbackCutoffFileName)
	if raw, err := os.ReadFile(cutoffPath); err == nil {
		var cutoff rollbackCutoff
		if json.Unmarshal(raw, &cutoff) == nil {
			resumeID, handled, rbErr := applyClaudeNativeRollback(rtDir, cfgDir, sessionRollbackParams{
				RoundID:         cutoff.CutRoundID,
				Inclusive:       cutoff.Inclusive,
				RemainingRounds: cutoff.RemainingRounds,
				DroppedTurns:    cutoff.DroppedTurns,
				KeptRoundIDs:    cutoff.KeptRoundIDs,
			})
			_ = os.Remove(cutoffPath)
			if rbErr == nil && handled {
				return resumeID, true
			}
		} else {
			_ = os.Remove(cutoffPath)
		}
	}

	st, err := loadClaudeNativeState(rtDir)
	if err != nil || st == nil || strings.TrimSpace(st.CLISessionID) == "" {
		return "", false
	}
	useCfg := strings.TrimSpace(st.ConfigDir)
	if useCfg == "" {
		useCfg = strings.TrimSpace(cfgDir)
	}
	jsonlPath := strings.TrimSpace(st.JSONLPath)
	if jsonlPath == "" {
		jsonlPath = findClaudeSessionJSONL(useCfg, st.CLISessionID)
	}
	if jsonlPath == "" {
		return "", false
	}
	if info, err := os.Stat(jsonlPath); err == nil && !info.IsDir() && info.Size() > 0 {
		return st.CLISessionID, true
	}
	return "", false
}

func (b *Bridge) handleSessionRollback(_ context.Context, raw json.RawMessage) (any, error) {
	var p sessionRollbackParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
	}
	s := b.getSession(strings.TrimSpace(p.SessionID))
	if s == nil {
		return sessionRollbackResult{Handled: false}, nil
	}
	s.mu.Lock()
	if s.activeTurn != nil {
		s.mu.Unlock()
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "cannot rollback while turn is active"}
	}
	rtDir := strings.TrimSpace(s.runtimeDataDir)
	s.mu.Unlock()
	if rtDir == "" {
		return sessionRollbackResult{Handled: false}, nil
	}

	// Stop the live Claude CLI child so its .jsonl is flushed and not being written to, while keeping the ACP bridge alive.
	s.stopProcess()

	resumeID, handled, err := applyClaudeNativeRollback(rtDir, b.effectiveConfigDir(), p)
	if err != nil {
		return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: err.Error()}
	}
	if !handled {
		return sessionRollbackResult{Handled: false}, nil
	}

	s.mu.Lock()
	s.resumeSessionID = resumeID
	s.cliSessionID = resumeID
	s.mu.Unlock()
	return sessionRollbackResult{Handled: true}, nil
}
