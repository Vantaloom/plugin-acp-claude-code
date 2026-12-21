package bridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestClaudeNativeRollbackTruncatesJSONLExactlyAndResumes(t *testing.T) {
	rtDir := t.TempDir()
	cfgDir := filepath.Join(rtDir, "claude-config")
	projDir := filepath.Join(cfgDir, "projects", "test-proj")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cliSID := "11111111-2222-4333-8444-555555555555"
	jsonlPath := filepath.Join(projDir, cliSID+".jsonl")

	round1 := "{\"type\":\"user\",\"uuid\":\"u1\"}\n{\"type\":\"assistant\",\"uuid\":\"a1\",\"signature\":\"sig_exact_1\"}\n"
	round2 := "{\"type\":\"user\",\"uuid\":\"u2\"}\n{\"type\":\"assistant\",\"uuid\":\"a2\"}\n"
	compactAndRound3 := "{\"type\":\"system\",\"subtype\":\"compact_boundary\"}\n{\"type\":\"user\",\"uuid\":\"u3\"}\n"
	if err := os.WriteFile(jsonlPath, []byte(round1+round2+compactAndRound3), 0o600); err != nil {
		t.Fatal(err)
	}

	st := &claudeNativeState{
		CLISessionID: cliSID,
		ConfigDir:    cfgDir,
		JSONLPath:    jsonlPath,
		Rounds: []claudeRoundOffset{
			{RoundID: "r1", PreOffset: 0, PostOffset: int64(len(round1))},
			{RoundID: "r2", PreOffset: int64(len(round1)), PostOffset: int64(len(round1) + len(round2))},
			{RoundID: "r3", PreOffset: int64(len(round1) + len(round2)), PostOffset: int64(len(round1) + len(round2) + len(compactAndRound3))},
		},
	}
	if err := saveClaudeNativeState(rtDir, st); err != nil {
		t.Fatal(err)
	}

	// Cold rollback to r2 (inclusive=true) -> must restore exact round1 bytes (even across compaction in r3)
	cutoffRaw, _ := json.Marshal(rollbackCutoff{
		CutRoundID:      "r2",
		Inclusive:       true,
		RemainingRounds: 1,
		DroppedTurns:    2,
		KeptRoundIDs:    []string{"r1"},
	})
	if err := os.WriteFile(filepath.Join(rtDir, rollbackCutoffFileName), cutoffRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	resumeID, ready := PrepareNativeResume(rtDir, cfgDir)
	if !ready || resumeID != cliSID {
		t.Fatalf("PrepareNativeResume = (%q, %v), want (%q, true)", resumeID, ready, cliSID)
	}
	gotBytes, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBytes) != round1 {
		t.Fatalf("jsonl after rollback:\ngot:  %q\nwant: %q", string(gotBytes), round1)
	}
}

func TestOfficialTrackKeepsSessionFile(t *testing.T) {
	b := &Bridge{opts: Options{OfficialTrack: true}}
	if !b.keepsSessionFile() {
		t.Fatal("expected official subscription track to persist native session file")
	}
}
