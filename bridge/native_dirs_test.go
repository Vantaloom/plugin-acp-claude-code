package bridge

import (
	"os"
	"path/filepath"
	"testing"
)

func TestClaudeNativeDirsForHashesAndTrackScoping(t *testing.T) {
	tempBase := filepath.Join(t.TempDir(), "claude")
	sid := "96952d14-68c6-4a65-a984-78be3736b3bf"
	scratch := filepath.Join(tempBase, "2745c2f1e02949ce", sid, "scratchpad")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgDir := t.TempDir()
	plansDir := filepath.Join(cfgDir, "plans")
	if err := os.MkdirAll(plansDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Official track: includes per-session scratchpad, excludes shared ~/.claude/plans.
	offDirs := claudeNativeDirsFor(tempBase, sid, cfgDir, true)
	if len(offDirs) != 1 || offDirs[0].Path != scratch || !offDirs[0].ReadOnly || offDirs[0].Label != "Claude Code · scratchpad" {
		t.Fatalf("unexpected official dirs: %+v", offDirs)
	}

	// Gateway / direct isolated track: includes both per-session scratchpad and isolated conversation plans.
	isoDirs := claudeNativeDirsFor(tempBase, sid, cfgDir, false)
	if len(isoDirs) != 2 || isoDirs[0].Path != scratch || isoDirs[1].Path != plansDir {
		t.Fatalf("unexpected isolated dirs: %+v", isoDirs)
	}

	// Unknown / traversal session IDs return nothing.
	if got := claudeNativeDirsFor(tempBase, "../bad", cfgDir, true); len(got) != 0 {
		t.Fatalf("expected empty on traversal session id, got %+v", got)
	}
}
