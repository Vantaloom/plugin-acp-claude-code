package bridge

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Compaction as the host sees it. When Claude Code compacts, it writes a summary and goes on from that; the summary
// comes right after `compact_boundary`, as a synthetic user frame. The host keeps it with the event: a context rebuilt
// later (another process, a rollback) starts from it instead of from everything that was folded away.
//
// The last messages before the boundary stay in the CLI's context word for word and the summary was written without
// them (`preserved_messages`), so the steps they hold are named at its end: whoever starts over from the summary knows
// they are done.

// compactionReport is a compaction whose summary frame has not come yet.
type compactionReport struct {
	trigger   string
	preTokens uint64
	keptUUIDs []string
}

// compactionResult is a finished compaction of the user's own /compact: the request that asked for it reports it.
type compactionResult struct {
	summary   string
	preTokens uint64
}

// maxStepNotes bounds what is remembered per frame; only the messages right before a boundary are ever looked up.
const maxStepNotes = 256

// noteStep remembers in one line what a main-thread assistant frame did, by its uuid.
func (s *claudeSession) noteStep(uuid string, toolName string, input json.RawMessage) {
	if uuid == "" || toolName == "" {
		return
	}
	args := []rune(strings.TrimSpace(string(input)))
	if len(args) > 300 {
		args = append(args[:300], '…')
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stepNotes == nil || len(s.stepNotes) >= maxStepNotes {
		s.stepNotes = map[string]string{}
	}
	s.stepNotes[uuid] = toolName + " " + string(args)
}

// onCompactBoundary: the CLI compacted. The report waits for the summary, which is the next main-thread frame.
func (b *Bridge) onCompactBoundary(s *claudeSession, rawLine []byte) {
	var f struct {
		CompactMetadata struct {
			Trigger           string `json:"trigger"`
			PreTokens         uint64 `json:"pre_tokens"`
			PreservedMessages struct {
				UUIDs []string `json:"uuids"`
			} `json:"preserved_messages"`
		} `json:"compact_metadata"`
	}
	_ = json.Unmarshal(rawLine, &f)
	rep := &compactionReport{
		trigger: strings.TrimSpace(f.CompactMetadata.Trigger), preTokens: f.CompactMetadata.PreTokens,
		keptUUIDs: f.CompactMetadata.PreservedMessages.UUIDs,
	}
	if rep.trigger == "" {
		rep.trigger = "auto"
	}
	s.mu.Lock()
	s.pendingCompaction = rep
	s.head.compactions++
	if n := len(rep.keptUUIDs); n > 0 {
		s.head.uuid = rep.keptUUIDs[n-1] // the kept messages follow the summary
	}
	s.mu.Unlock()
}

// settleCompaction reports the compaction that waits for its summary, once the frame after the boundary is here. A
// frame that is not the summary leaves the report without one.
func (b *Bridge) settleCompaction(s *claudeSession, frameType string, rawLine []byte) {
	s.mu.Lock()
	rep := s.pendingCompaction
	s.pendingCompaction = nil
	var steps []string
	if rep != nil {
		for _, id := range rep.keptUUIDs {
			if note := s.stepNotes[id]; note != "" {
				steps = append(steps, note)
			}
		}
	}
	s.mu.Unlock()
	if rep == nil {
		return
	}
	summary := ""
	if frameType == "user" {
		var f struct {
			UUID        string `json:"uuid"`
			IsSynthetic bool   `json:"isSynthetic"`
			Message     struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(rawLine, &f) == nil && f.IsSynthetic {
			summary = compactSummaryText(userContentText(f.Message.Content))
			if len(rep.keptUUIDs) == 0 {
				s.noteHead(f.UUID)
			}
		}
	}
	if summary != "" && len(steps) > 0 {
		summary += "\n\nSteps already done after this summary was written:\n- " + strings.Join(steps, "\n- ")
	}
	s.mu.Lock()
	if ts := s.activeTurn; ts != nil && ts.isCompactTurn {
		ts.compaction = &compactionResult{summary: summary, preTokens: rep.preTokens}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	detail := ""
	if rep.preTokens > 0 {
		detail = fmt.Sprintf("压缩前 %d tokens", rep.preTokens)
	}
	b.emitUpdate(s.id, map[string]any{
		"sessionUpdate": "context_compaction",
		"title":         "上下文已压缩",
		"detail":        detail,
		"status":        "completed",
		"_meta":         map[string]any{"trigger": rep.trigger, "preTokens": rep.preTokens, "summary": summary},
	})
}

// compactSummaryText takes the summary out of the message the CLI continues from: in front of it stands why there is a
// summary, behind it where this process keeps the transcript and how to go on — both only true for the running CLI.
func compactSummaryText(text string) string {
	body := strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if _, after, ok := strings.Cut(body, "Summary:\n"); ok {
		body = after
	}
	for _, tail := range []string{
		"\nThe messages after this summary are the most recent messages",
		"\nContinue the conversation from where it left off",
		"\nIf you need specific details from before compaction",
	} {
		if i := strings.LastIndex(body, tail); i >= 0 {
			body = body[:i]
		}
	}
	return strings.TrimSpace(body)
}
