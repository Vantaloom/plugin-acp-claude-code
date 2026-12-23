package bridge

import (
	"path/filepath"
	"strings"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

// A long task that Claude Code compacts by itself several times: every compaction tells the host the summary that is
// left in the context, so a context rebuilt later starts from it (the host cuts its replay there).
func TestRealCLICompactionsCarryTheSummary(t *testing.T) {
	model := newScriptedModel(t, nil)
	h := startRealCLI(t, model, nil)
	model.setNext(readsThenDone(h.bigFiles(9), "all done"))
	h.mustPrompt("r1", "read every part, one after the other")

	got := h.compactions()
	if model.summaryCount() < 2 {
		t.Fatalf("the task was compacted %d times, want at least 2", model.summaryCount())
	}
	if len(got) != model.summaryCount() {
		t.Fatalf("%d finished compactions reported, the CLI made %d", len(got), model.summaryCount())
	}
	for i, s := range got {
		if !strings.Contains(s, summaryMark) || strings.Contains(s, "This session is being continued") || strings.Contains(s, "read the full transcript at") {
			t.Fatalf("compaction %d: summary %q", i+1, s)
		}
	}

	// The user's own /compact.
	model.setNext(says("ok"))
	h.mustPrompt("r2", "one more thing")
	h.call(acp.MethodSessionCompact, acp.SessionCompactParams{SessionID: h.sid}, nil)
	all := h.compactions()
	if last := all[len(all)-1]; !strings.Contains(last, summaryMark) {
		t.Fatalf("the /compact event carries no summary: %q", last)
	}
}

// Retrying after compactions: the round that comes back starts from exactly what the model had before it.
func TestRealCLIRollbackReturnsToTheSameContext(t *testing.T) {
	model := newScriptedModel(t, says("ok"))
	h := startRealCLI(t, model, nil)
	files := h.bigFiles(9)
	h.mustPrompt("r1", "first question ALPHA")

	model.setNext(readsThenDone(files, "all done"))
	h.mustPrompt("r2", "read every part BETA")
	model.setNext(says("ok"))
	h.mustPrompt("r3", "short question GAMMA")
	before := model.last()
	if before.newestSummary() < 2 {
		t.Fatalf("the long task left summary %d, want the second or later", before.newestSummary())
	}

	// The round after the long task.
	if !h.rollback("r3", 2) {
		t.Fatal("the CLI did not go back to before r3")
	}
	h.mustPrompt("r3b", "short question GAMMA")
	sameContext(t, "retry of the round after the compactions", before, model.last())

	// The long task itself: back to before its compactions.
	if !h.rollback("r2", 1) {
		t.Fatal("the CLI did not go back to before r2")
	}
	h.mustPrompt("r2b", "short question DELTA")
	got := model.last()
	if !got.contains("ALPHA") || got.contains("BETA") || got.newestSummary() != 0 {
		t.Fatalf("after going back to before the long task: ALPHA %v, BETA %v, summary %d", got.contains("ALPHA"), got.contains("BETA"), got.newestSummary())
	}
	// And the session goes on from there, another rollback included.
	h.mustPrompt("r3c", "short question EPSILON")
	last := model.last()
	if !h.rollback("r3c", 2) {
		t.Fatal("the CLI did not go back to before r3c")
	}
	h.mustPrompt("r3d", "short question EPSILON")
	sameContext(t, "rollback inside the copy", last, model.last())
}

// A round after the user's /compact goes back to the compacted context, not to what was folded away.
func TestRealCLIRollbackAfterManualCompact(t *testing.T) {
	model := newScriptedModel(t, nil)
	h := startRealCLI(t, model, nil)
	model.setNext(readsThenDone(h.bigFiles(2), "done"))
	h.mustPrompt("r1", "read both parts")
	h.call(acp.MethodSessionCompact, acp.SessionCompactParams{SessionID: h.sid}, nil)
	model.setNext(says("ok"))
	h.mustPrompt("r2", "question BETA")
	before := model.last()
	if !h.rollback("r2", 1) {
		t.Fatal("the CLI did not go back to before r2")
	}
	h.mustPrompt("r2b", "question BETA")
	sameContext(t, "retry after /compact", before, model.last())
}

// A failed round: going on keeps what it did, retrying it drops exactly that.
func TestRealCLIFailedRound(t *testing.T) {
	model := newScriptedModel(t, says("ok"))
	h := startRealCLI(t, model, nil)
	files := h.bigFiles(1)
	h.mustPrompt("r1", "first question ALPHA")
	step := 0
	fail := func(modelRequest) modelReply {
		if step++; step == 1 {
			return modelReply{text: "step", calls: []modelCall{{"Read", map[string]any{"file_path": files[0]}}}}
		}
		return modelReply{status: 400, errMsg: "upstream says no"}
	}
	model.setNext(fail)
	if _, err := h.prompt("r2", "work BETA"); err == nil || !strings.Contains(err.Error(), "upstream says no") {
		t.Fatalf("the failure reads %v", err)
	}
	model.setNext(says("ok"))
	h.mustPrompt("r3", "go on GAMMA")
	if got := model.last(); !got.contains("BETA") || !got.contains("file 1 line 5") {
		t.Fatal("going on after a failure lost what the failed round did")
	}
	// r3 goes, the failed round's work stays.
	if !h.rollback("r3", 2) {
		t.Fatal("no way back to after the failed round")
	}
	h.mustPrompt("r3b", "go on DELTA")
	if got := model.last(); !got.contains("BETA") || !got.contains("file 1 line 5") || got.contains("GAMMA") {
		t.Fatal("going back to after the failed round lost its work or kept the dropped round")
	}
	// The failed round itself goes.
	if !h.rollback("r2", 1) {
		t.Fatal("no way back to before the failed round")
	}
	h.mustPrompt("r2b", "work again EPSILON")
	if got := model.last(); !got.contains("ALPHA") || got.contains("BETA") || got.contains("DELTA") {
		t.Fatal("retrying the failed round did not start from the round before it")
	}
}

// The CLI dies (a crash, a kill): the next prompt starts it again on the same session.
func TestRealCLIGoesOnAfterTheProcessDied(t *testing.T) {
	model := newScriptedModel(t, nil)
	h := startRealCLI(t, model, nil)
	model.setNext(readsThenDone(h.bigFiles(6), "done"))
	h.mustPrompt("r1", "read every part ALPHA")
	model.setNext(says("ok"))
	h.mustPrompt("r2", "question BETA")
	before := model.last()

	s := h.b.getSession(h.sid)
	s.mu.Lock()
	mp := s.mp
	s.mu.Unlock()
	_ = mp.KillTree()
	<-mp.Done()
	h.mustPrompt("r3", "question GAMMA")
	got := model.last()
	if !got.contains("BETA") || got.newestSummary() != before.newestSummary() || got.tokens > before.tokens*11/10 {
		t.Fatalf("after the restart: BETA %v, summary %d (was %d), %d tokens (was %d)",
			got.contains("BETA"), got.newestSummary(), before.newestSummary(), got.tokens, before.tokens)
	}
}

func sameContext(t *testing.T, what string, want, got modelRequest) {
	t.Helper()
	t.Logf("%s: %d tokens before, %d after", what, want.tokens, got.tokens)
	if got.newestSummary() != want.newestSummary() || got.tokens > want.tokens*102/100 || got.tokens < want.tokens*98/100 {
		t.Fatalf("%s: summary %d and %d tokens, want summary %d and %d tokens", what, got.newestSummary(), got.tokens, want.newestSummary(), want.tokens)
	}
}

// The official subscription (here against the scripted model, with a config directory of the test's own): the same
// summaries and the same way back, except that no session file is written into the user's directory — before a
// compaction the host takes over.
func TestRealCLIOfficialTrackGoesOnInItsSession(t *testing.T) {
	model := newScriptedModel(t, says("ok"))
	h := startRealCLI(t, model, func(o *Options) {
		o.GatewayBaseURL, o.OfficialTrack = "", true
		t.Setenv("ANTHROPIC_BASE_URL", model.srv.URL)
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "test")
	})
	files := h.bigFiles(6)
	h.mustPrompt("r1", "first question ALPHA")
	model.setNext(readsThenDone(files, "all done"))
	h.mustPrompt("r2", "read every part BETA")
	model.setNext(says("ok"))
	h.mustPrompt("r3", "short question GAMMA")
	before := model.last()
	if got := h.compactions(); len(got) == 0 || !strings.Contains(got[0], summaryMark) {
		t.Fatalf("compactions: %q", got)
	}
	if !h.rollback("r3", 2) {
		t.Fatal("the CLI did not go back to before r3")
	}
	h.mustPrompt("r3b", "short question GAMMA")
	sameContext(t, "retry", before, model.last())
	files2, _ := filepath.Glob(filepath.Join(h.cfgDir, "projects", "*", "*.jsonl"))
	if h.rollback("r2", 1) {
		t.Fatal("the bridge claims to be before the compaction")
	}
	if now, _ := filepath.Glob(filepath.Join(h.cfgDir, "projects", "*", "*.jsonl")); len(now) != len(files2) {
		t.Fatalf("session files were written: %v", now)
	}
}
