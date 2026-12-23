package bridge

import (
	"os"
	"strings"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

// A model that is not Anthropic's, whose window only the gateway knows: the CLI compacts in time, and the window shown
// is the model's. Another model brings its own window, in the same session.
func TestRealCLIWorksWithTheWindowOfTheModel(t *testing.T) {
	model := newScriptedModel(t, says("ok"))
	h := startRealCLI(t, model, func(o *Options) {
		t.Setenv("CLAUDE_CODE_AUTO_COMPACT_WINDOW", "")
		_ = os.Unsetenv("CLAUDE_CODE_AUTO_COMPACT_WINDOW")
		o.ModelWindows = map[string]uint64{"fake-model": 100_000, "large-model": 300_000, "small-model": 60_000}
	})
	files := h.bigFiles(8)
	shown := func() any {
		all := h.updatesOf("usage_update")
		return all[len(all)-1]["size"]
	}
	model.setNext(readsThenDone(files, "all done"))
	h.mustPrompt("r1", "read every part ALPHA")
	largest := uint64(0)
	for _, r := range model.main() {
		largest = max(largest, uint64(r.tokens))
	}
	t.Logf("%d compactions, largest request %d tokens, window shown %v", len(h.compactions()), largest, shown())
	if len(h.compactions()) == 0 || largest > 100_000 || shown() != float64(100_000) {
		t.Fatal("the CLI does not know the window")
	}
	use := func(id string) {
		h.call(acp.MethodSessionSetConfig, acp.SessionSetConfigOptionParams{SessionID: h.sid, ConfigID: "model", Value: id}, nil)
		model.setNext(says("ok"))
		h.mustPrompt("on "+id, "go on with "+id)
		if last := model.last(); !last.contains(`"model":"` + id + `"`) || !strings.Contains(last.raw, summaryMark) {
			t.Fatalf("on %s: %d tokens, %.200s", id, last.tokens, last.raw)
		}
	}
	if use("large-model"); shown() != float64(300_000) {
		t.Errorf("on the larger model: %v", shown())
	}
	if use("small-model"); shown() != float64(60_000) {
		t.Errorf("on the smaller model: %v", shown())
	}
}
