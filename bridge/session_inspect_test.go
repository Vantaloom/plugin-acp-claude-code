package bridge

import (
	"encoding/json"
	"testing"
)

func TestParseClaudeContextSources(t *testing.T) {
	raw := json.RawMessage(`{
		"totalTokens": 9000,
		"memoryFiles": [
			{"path": "D:/repo/CLAUDE.md", "type": "Project", "tokens": 1200},
			{"path": "C:/Users/u/.claude/projects/D--repo/memory/MEMORY.md", "type": "AutoMem", "tokens": 300}
		],
		"skills": {"totalSkills": 2, "includedSkills": 2, "tokens": 80, "skillFrontmatter": [
			{"name": "pdf", "source": "userSettings", "path": "C:/Users/u/.claude/skills/pdf/SKILL.md", "tokens": 40},
			{"name": "review", "source": "plugin", "pluginName": "code-review", "tokens": 40}
		]}
	}`)
	memory, skills := ParseClaudeContextSources(raw)
	if memory == nil || len(memory.Items) != 2 || skills == nil || len(skills.Items) != 2 {
		t.Fatalf("memory = %+v, skills = %+v", memory, skills)
	}
	if m := memory.Items[0]; m.Kind != "instructions" || m.Scope != "project" || m.Name != "CLAUDE.md" || m.Tokens != 1200 {
		t.Fatalf("CLAUDE.md = %+v", m)
	}
	if m := memory.Items[1]; m.Kind != "memory" || m.Scope != "auto" {
		t.Fatalf("auto memory = %+v", m)
	}
	if s := skills.Items[1]; s.Scope != "plugin · code-review" || s.Path != "" {
		t.Fatalf("plugin skill = %+v", s)
	}

	// An older CLI that reports neither: both unknown, not empty.
	memory, skills = ParseClaudeContextSources(json.RawMessage(`{"totalTokens": 10}`))
	if memory != nil || skills != nil {
		t.Fatalf("unreported = %+v / %+v", memory, skills)
	}
	// Reported but empty: known, none.
	memory, _ = ParseClaudeContextSources(json.RawMessage(`{"memoryFiles": []}`))
	if memory == nil || len(memory.Items) != 0 {
		t.Fatalf("empty = %+v", memory)
	}
}
