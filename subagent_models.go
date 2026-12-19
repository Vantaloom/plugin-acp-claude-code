package main

import (
	"encoding/json"
	"strings"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// Sub-agent models for Claude Code's own Agent tool (E6 D, gateway track only — official subscription and direct
// mode are never touched). Environment adaptation, not prompt or tool changes: the Agent tool's `model` takes the
// aliases sonnet / opus / haiku / fable (Claude Code 2.1.278), and the CLI resolves each through
// ANTHROPIC_DEFAULT_<ALIAS>_MODEL; CLAUDE_CODE_SUBAGENT_MODEL is the model a sub-agent gets when none is named.

// claudeSubagentAliasOrder is the order the conversation's sub-agent models take the aliases in.
var claudeSubagentAliasOrder = []string{"opus", "sonnet", "haiku", "fable"}

// claudeSubagentModels maps the conversation's sub-agent models onto the aliases: the first four in order. With
// inheriting off, the remaining aliases and the default point at the first sub-agent model, so no alias reaches a
// model the conversation does not allow; with inheriting on they are left alone (they stay the caller's model) and
// an unnamed sub-agent inherits.
func claudeSubagentModels(ids []string, inheritDisabled bool) (aliases []*acphostv1.SubagentModelAlias, defaultModel string) {
	var clean []string
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return nil, ""
	}
	for i, alias := range claudeSubagentAliasOrder {
		switch {
		case i < len(clean):
			aliases = append(aliases, &acphostv1.SubagentModelAlias{Alias: alias, ModelId: clean[i]})
		case inheritDisabled:
			aliases = append(aliases, &acphostv1.SubagentModelAlias{Alias: alias, ModelId: clean[0]})
		}
	}
	if inheritDisabled {
		defaultModel = clean[0]
	}
	return aliases, defaultModel
}

// claudeSubagentEnv is the CLI environment for the mapping.
func claudeSubagentEnv(aliases []*acphostv1.SubagentModelAlias, defaultModel string) []string {
	var env []string
	for _, a := range aliases {
		env = append(env, "ANTHROPIC_DEFAULT_"+strings.ToUpper(a.GetAlias())+"_MODEL="+a.GetModelId())
	}
	if defaultModel != "" {
		env = append(env, "CLAUDE_CODE_SUBAGENT_MODEL="+defaultModel)
	}
	return env
}

// applyClaudeSubagentModels wires the mapping into the launch: the built-in bridge sets the CLI's environment after
// its own model defaults (VTL_CLAUDE_SUBAGENT_ENV), the external wrapper passes its environment straight to the CLI.
// The plan reports the mapping so the host tells the agent exactly what its aliases mean.
func applyClaudeSubagentModels(req *acphostv1.PrepareLaunchRequest, draft *adapterkit.LaunchDraft, builtinBridge bool) {
	aliases, def := claudeSubagentModels(req.GetSubagentModelIds(), req.GetSubagentInheritDisabled())
	if len(aliases) == 0 && def == "" {
		return
	}
	env := claudeSubagentEnv(aliases, def)
	if builtinBridge {
		raw, _ := json.Marshal(env)
		draft.Env = append(draft.Env, "VTL_CLAUDE_SUBAGENT_ENV="+string(raw))
	} else {
		draft.Env = append(draft.Env, env...)
	}
	draft.SubagentModelAliases = aliases
	draft.SubagentDefaultModel = def
	draft.SubagentModelChoice = "The `model` choices of your Agent tool"
}
