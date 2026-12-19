package main

import (
	"slices"
	"testing"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

func aliasMap(as []*acphostv1.SubagentModelAlias) map[string]string {
	out := map[string]string{}
	for _, a := range as {
		out[a.GetAlias()] = a.GetModelId()
	}
	return out
}

// E6 D: the conversation's sub-agent models become the Agent tool's aliases; with inheriting off no alias and no
// unnamed sub-agent can reach a model the conversation does not allow.
func TestClaudeSubagentAliases(t *testing.T) {
	aliases, def := claudeSubagentModels([]string{"ch1::a", "ch1::b"}, false)
	if m := aliasMap(aliases); len(m) != 2 || m["opus"] != "ch1::a" || m["sonnet"] != "ch1::b" || def != "" {
		t.Fatalf("inherit on: %v default %q", m, def)
	}
	aliases, def = claudeSubagentModels([]string{"ch1::a", "ch1::b"}, true)
	if m := aliasMap(aliases); len(m) != 4 || m["haiku"] != "ch1::a" || m["fable"] != "ch1::a" || def != "ch1::a" {
		t.Fatalf("inherit off: %v default %q", m, def)
	}
	if aliases, def := claudeSubagentModels(nil, true); aliases != nil || def != "" {
		t.Fatal("no sub-agent models: nothing wired")
	}
	env := claudeSubagentEnv(claudeSubagentModels([]string{"ch1::a"}, true))
	for _, want := range []string{"ANTHROPIC_DEFAULT_OPUS_MODEL=ch1::a", "ANTHROPIC_DEFAULT_FABLE_MODEL=ch1::a", "CLAUDE_CODE_SUBAGENT_MODEL=ch1::a"} {
		if !slices.Contains(env, want) {
			t.Fatalf("env lacks %s: %v", want, env)
		}
	}

	// The built-in bridge gets them as one variable (it applies them after its own model defaults); the plan reports
	// the mapping for the host's notice.
	draft := &adapterkit.LaunchDraft{}
	applyClaudeSubagentModels(&acphostv1.PrepareLaunchRequest{SubagentModelIds: []string{"ch1::a"}}, draft, true)
	if len(draft.SubagentModelAliases) != 1 || !slices.ContainsFunc(draft.Env, func(e string) bool { return len(e) > 24 && e[:24] == "VTL_CLAUDE_SUBAGENT_ENV=" }) {
		t.Fatalf("bridge launch: aliases %v env %v", draft.SubagentModelAliases, draft.Env)
	}
}
