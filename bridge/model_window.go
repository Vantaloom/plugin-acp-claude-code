package bridge

import (
	"strconv"
	"strings"
)

// The context windows of the conversation's models, as the gateway knows them (Options.ModelWindows). The CLI knows
// those of Anthropic's models. It takes every other model for one with a million tokens: it shows that window, and
// compacts only once the model service has refused a request, if the service refuses it at all.

// smallestCLIWindow: the CLI keeps so much of the window free that with less it compacts every other step, and gives up
// after three times. A model with less is compacted when the service refuses.
const smallestCLIWindow = 100_000

// cliWindow is the window the CLI is told for a model, 0 = it knows best.
func (b *Bridge) cliWindow(modelID string) uint64 {
	if window := b.opts.ModelWindows[strings.TrimSpace(modelID)]; window > 0 {
		return max(window, smallestCLIWindow)
	}
	return 0
}

func (b *Bridge) modelWindowEnv(modelID string) []string {
	if window := b.cliWindow(modelID); window > 0 {
		return []string{"CLAUDE_CODE_MAX_CONTEXT_TOKENS=" + strconv.FormatUint(window, 10)}
	}
	return nil
}

// measuredWindow is what the conversation has: the window the CLI works with, or the model's own when that is smaller.
func (b *Bridge) measuredWindow(modelID string, reported uint64) uint64 {
	if window := b.opts.ModelWindows[strings.TrimSpace(modelID)]; window > 0 && (window < reported || reported == 0) {
		return window
	}
	return reported
}

// restartsForWindow: the CLI learns a window only when it starts. When the next model has another one, the next prompt
// starts it again on the same session, unless something of the session is still running in it.
func (b *Bridge) restartsForWindow(s *claudeSession, from, to string) bool {
	if b.cliWindow(from) == b.cliWindow(to) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeTurn == nil && !s.turnInFlight && !s.hasRunningTasksLocked() && strings.TrimSpace(s.cliSessionID) != "" && b.keepsSessionFile()
}
