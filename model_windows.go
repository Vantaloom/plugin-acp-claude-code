package main

import (
	"encoding/json"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

const envModelWindows = "VTL_CLAUDE_MODEL_WINDOWS"

// applyClaudeModelWindows gives the bridge the windows the gateway knows (bridge/model_window.go).
func applyClaudeModelWindows(req *acphostv1.PrepareLaunchRequest, draft *adapterkit.LaunchDraft) {
	windows := map[string]uint64{}
	for _, m := range req.GetConversationModels() {
		if m.GetContextWindow() > 0 {
			windows[m.GetId()] = m.GetContextWindow()
		}
	}
	if len(windows) > 0 {
		raw, _ := json.Marshal(windows)
		draft.Env = append(draft.Env, envModelWindows+"="+string(raw))
	}
}
