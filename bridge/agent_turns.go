package bridge

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// Turns Claude Code starts by itself (L81): a /loop wake-up (ScheduleWakeup), a cron job, a Monitor event, a background
// sub-agent's follow-up. The CLI runs them without a prompt from us; before L81 the bridge dropped every frame that came
// with no turn of its own running, so the whole turn was lost. Now such a turn is the agent's own: the host is told
// (acp.MethodVantaloomAgentTurnStarted), keeps it as a turn and hands it interjections through the same hooks as any
// turn; its `result` ends it (MethodVantaloomAgentTurnEnded).
//
// When it starts: a `command_lifecycle` frame with state started (CLIs with the lifecycle capability; its wakeup_source
// tells a scheduled wake-up), else the first main-thread frame of the turn — a <task-notification> the CLI hands the
// model, or the model's output. Never while an interrupted turn of ours is still draining (turnInFlight): its late
// frames are not a new turn.

// beginAgentTurn opens the agent's own turn when none runs. Reports whether it did.
func (b *Bridge) beginAgentTurn(s *claudeSession, trigger, title, detail string) bool {
	s.mu.Lock()
	if s.activeTurn != nil || s.turnInFlight {
		s.mu.Unlock()
		return false
	}
	s.turnSeq++
	ts := &activeTurnState{
		seq:         s.turnSeq,
		seenTools:   make(map[string]string),
		doneCh:      make(chan turnOutcome, 1),
		agentTurnID: fmt.Sprintf("%s-turn-%d", s.id, s.turnSeq),
	}
	s.markTurnStartedLocked(ts)
	s.goalClearRequested = false
	s.mu.Unlock()
	if err := b.acpPeer.Notify(acp.MethodVantaloomAgentTurnStarted, acp.AgentTurnStartedParams{
		SessionID: s.id,
		TurnID:    ts.agentTurnID,
		Trigger:   trigger,
		Title:     title,
		Detail:    detail,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "[claude-code] reporting the turn the CLI started failed: %v\n", err)
	}
	return true
}

// endAgentTurn reports the end of the agent's own turn (its `result`).
func (b *Bridge) endAgentTurn(s *claudeSession, ts *activeTurnState, out turnOutcome) {
	stop := "end_turn"
	if out.isErr {
		stop = "error"
	}
	if err := b.acpPeer.Notify(acp.MethodVantaloomAgentTurnEnded, acp.AgentTurnEndedParams{
		SessionID:  s.id,
		TurnID:     ts.agentTurnID,
		StopReason: stop,
		Error:      out.errMsg,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "[claude-code] reporting the end of the turn the CLI started failed: %v\n", err)
	}
}

// onCommandLifecycle: `{type:"command_lifecycle", state, wakeup_source}` — a turn the CLI queues or starts.
func (b *Bridge) onCommandLifecycle(s *claudeSession, rawLine []byte) {
	var f struct {
		State        string `json:"state"`
		WakeupSource string `json:"wakeup_source"`
	}
	if json.Unmarshal(rawLine, &f) != nil || !strings.EqualFold(strings.TrimSpace(f.State), "started") {
		return
	}
	trigger := acp.AgentTurnTriggerAgent
	if src := strings.ToLower(f.WakeupSource); strings.Contains(src, "wakeup") || strings.Contains(src, "schedule") || strings.Contains(src, "cron") || strings.Contains(src, "loop") {
		trigger = acp.AgentTurnTriggerSchedule
	}
	b.beginAgentTurn(s, trigger, "", "")
}

// beginTurnForNotification: a <task-notification> reaching the model with no turn running opens the turn it starts —
// a Monitor event (no <status>) or a background task's end.
func (b *Bridge) beginTurnForNotification(s *claudeSession, content json.RawMessage) {
	text := userContentText(content)
	if !strings.Contains(text, "<task-notification>") {
		return
	}
	trigger := acp.AgentTurnTriggerAgent
	if xmlField(text, "status") == "" {
		trigger = acp.AgentTurnTriggerMonitor
	}
	detail := xmlField(text, "summary")
	if detail == "" {
		detail = xmlField(text, "event")
	}
	b.beginAgentTurn(s, trigger, "", detail)
}

// userContentText is a user message's text (a plain string or its text blocks).
func userContentText(content json.RawMessage) string {
	var str string
	if json.Unmarshal(content, &str) == nil {
		return str
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, blk := range blocks {
		if blk.Type == "text" {
			parts = append(parts, blk.Text)
		}
	}
	return strings.Join(parts, "\n")
}
