package bridge

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// "/plan <task>" (acp.PlanTurnCommand) runs one turn in Claude Code's own `plan` permission mode: before the turn the
// CLI is switched with the `set_permission_mode` control request, the next normal turn switches it back to the
// conversation's mode. Inside the turn Claude plans read-only and asks to leave plan mode with ExitPlanMode; the plan
// is shown in the flow as its reply and the question goes to the approval card (approved: Claude carries on in the
// same turn, the CLI back in the mode it had before; rejected: it stays in plan mode for the rest of the turn).

const exitPlanModeToolName = "ExitPlanMode"

// claudeBridgeCommands adds what the bridge serves itself to the CLI's own commands (the CLI's wins on a name clash).
func claudeBridgeCommands(cliCommands []acp.AvailableCommand) []acp.AvailableCommand {
	return acp.WithCommand(cliCommands, acp.PlanTurnCommand())
}

// applyTurnPermissionMode puts the CLI in plan mode for a plan turn and back in the conversation's mode on the first
// turn after one.
func (b *Bridge) applyTurnPermissionMode(ctx context.Context, s *claudeSession, plan bool) error {
	s.mu.Lock()
	wasPlan := s.planTurn
	userMode := s.modeID
	s.mu.Unlock()
	var mode string
	switch {
	case plan:
		mode = "plan"
	case wasPlan:
		mode = mapVantaloomModeToClaude(userMode, b.opts.OfficialTrack)
	default:
		return nil
	}
	if _, err := b.sendControlRequest(ctx, s, "mode", map[string]any{
		"subtype": "set_permission_mode",
		"mode":    mode,
	}, 5*time.Second); err != nil {
		return err
	}
	s.mu.Lock()
	s.planTurn = plan
	s.mu.Unlock()
	return nil
}

// showProposedPlan puts the plan ExitPlanMode carries (the CLI adds it to the tool input) into the flow as Claude's
// reply, so the user reads it before deciding on the approval card.
func (b *Bridge) showProposedPlan(sessionID string, input json.RawMessage) {
	var in struct {
		Plan string `json:"plan"`
	}
	if json.Unmarshal(input, &in) != nil || strings.TrimSpace(in.Plan) == "" {
		return
	}
	b.emitUpdate(sessionID, map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       acp.TextBlock(strings.TrimSpace(in.Plan) + "\n\n"),
	})
}
