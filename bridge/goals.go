package bridge

import (
	"encoding/json"
	"fmt"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// Claude Code goals (L81). The user sets one by typing `/goal <condition>` (`/goal clear` drops it); an evaluator judges
// it each time the turn would end and either clears it (met) or lets the same turn go on (not met yet). On stream-json:
//
//   - the CLI answers the command with a `<synthetic>` assistant message ("Goal set: …", "Goal cleared…"). That is not
//     an API error: before L81 the bridge took every `<synthetic>` message for one, so a /goal turn with nothing else to
//     say ended as failed. Its text is not shown either — the state is on the goal row.
//   - a top-level `{"type":"active_goal","value":{condition, iterations, set_at, last_reason} | null}` frame after each
//     evaluation (not in the public SDK union; claude-agent-acp reads it the same way). null: the goal is gone — met,
//     unless the user cleared it in this turn.
//
// Each becomes a goal snapshot (acp.GoalSnapshotUpdate): one tool call id per turn, so the goal's row updates in place.
// As claude-agent-acp does, the bridge reports the goal from the user's `/goal` text at once, before the CLI's reply.

// goalCommandArg is the argument of a `/goal` prompt (ok = the prompt is one). Only its first line counts: the host may
// append context after the user's text.
func goalCommandArg(prompt []acp.ContentBlock) (string, bool) {
	for _, blk := range prompt {
		if blk.Type != "" && blk.Type != "text" {
			continue
		}
		t := strings.TrimSpace(blk.Text)
		if t == "" {
			continue
		}
		line := strings.TrimSpace(strings.SplitN(t, "\n", 2)[0])
		if line == "/goal" {
			return "", true
		}
		if rest, ok := strings.CutPrefix(line, "/goal "); ok {
			return strings.TrimSpace(rest), true
		}
		return "", false
	}
	return "", false
}

// noteGoalCommand reports the goal a `/goal` prompt sets or clears (the turn is already open).
func (b *Bridge) noteGoalCommand(s *claudeSession, prompt []acp.ContentBlock) {
	arg, ok := goalCommandArg(prompt)
	if !ok || arg == "" {
		return
	}
	if strings.EqualFold(arg, "clear") {
		s.mu.Lock()
		s.goalClearRequested = true
		var last acp.GoalSnapshot
		if s.goal != nil {
			last = *s.goal
		}
		s.mu.Unlock()
		last.Status = acp.GoalStatusCleared
		b.emitGoal(s, last)
		return
	}
	b.emitGoal(s, acp.GoalSnapshot{Objective: arg, Status: acp.GoalStatusActive})
}

// onActiveGoal handles a top-level active_goal frame.
func (b *Bridge) onActiveGoal(s *claudeSession, rawLine []byte) {
	var f struct {
		Value *struct {
			Condition  string `json:"condition"`
			Iterations int    `json:"iterations"`
			LastReason string `json:"last_reason"`
		} `json:"value"`
	}
	if json.Unmarshal(rawLine, &f) != nil {
		return
	}
	if f.Value != nil {
		b.emitGoal(s, acp.GoalSnapshot{
			Objective:  strings.TrimSpace(f.Value.Condition),
			Status:     acp.GoalStatusActive,
			Iterations: f.Value.Iterations,
			LastReason: strings.TrimSpace(f.Value.LastReason),
		})
		return
	}
	s.mu.Lock()
	prev := s.goal
	cleared := s.goalClearRequested
	s.mu.Unlock()
	if prev == nil || prev.Status == acp.GoalStatusCleared || prev.Status == acp.GoalStatusComplete {
		return // no goal was known: nothing ended
	}
	snap := *prev
	snap.Status = acp.GoalStatusComplete
	if cleared {
		snap.Status = acp.GoalStatusCleared
	}
	b.emitGoal(s, snap)
}

// goalAck reads a `<synthetic>` reply to /goal ("Goal set: <condition>", "Goal cleared…", "Goal paused…"); ok = it is one.
func goalAck(text string) (acp.GoalSnapshot, bool) {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "Goal ") {
		return acp.GoalSnapshot{}, false
	}
	switch {
	case strings.HasPrefix(t, "Goal set:"):
		return acp.GoalSnapshot{Objective: strings.TrimSpace(strings.TrimPrefix(t, "Goal set:")), Status: acp.GoalStatusActive}, true
	case strings.HasPrefix(t, "Goal cleared"):
		return acp.GoalSnapshot{Status: acp.GoalStatusCleared}, true
	case strings.HasPrefix(t, "Goal paused"):
		return acp.GoalSnapshot{Status: acp.GoalStatusPaused}, true
	}
	// "Goal active: … (N turns)" and other status lines: a /goal reply, nothing new to report.
	return acp.GoalSnapshot{}, true
}

// onGoalAck reports what a /goal reply says, completing it with the goal already known.
func (b *Bridge) onGoalAck(s *claudeSession, snap acp.GoalSnapshot) {
	if snap.Status == "" {
		return
	}
	s.mu.Lock()
	prev := s.goal
	s.mu.Unlock()
	if snap.Objective == "" && prev != nil {
		snap.Objective = prev.Objective
		snap.Iterations = prev.Iterations
	}
	if snap.Status == acp.GoalStatusCleared {
		s.mu.Lock()
		s.goalClearRequested = true
		s.mu.Unlock()
	}
	b.emitGoal(s, snap)
}

// emitGoal reports a goal snapshot: the first of a turn opens the goal's row, later ones update it.
func (b *Bridge) emitGoal(s *claudeSession, snap acp.GoalSnapshot) {
	s.mu.Lock()
	kept := snap
	s.goal = &kept
	var seq uint64
	if s.activeTurn != nil {
		seq = s.activeTurn.seq
	}
	first := seq == 0 || seq != s.goalTurnSeq
	if first {
		s.goalTurnSeq = seq
		s.goalCallN++
	}
	id := fmt.Sprintf("goal-%s-%d", s.id, s.goalCallN)
	s.mu.Unlock()
	b.emitUpdate(s.id, acp.GoalSnapshotUpdate(id, snap, first))
}
