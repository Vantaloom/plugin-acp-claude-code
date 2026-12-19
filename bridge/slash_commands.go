package bridge

import (
	"encoding/json"
	"regexp"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// Claude Code reports its slash commands in the control `initialize` reply. They are passed on as ACP
// available_commands_update the way the reference adapter (claude-agent-acp, slash-commands.ts) does: commands that
// only work in Claude's own terminal are dropped, MCP prompts are renamed "mcp:<name>", names with whitespace and
// duplicates are skipped. Picking one sends "/name args" as prompt text, which the CLI runs itself.

// claudeTerminalOnlyCommands cannot run without Claude Code's own terminal UI.
var claudeTerminalOnlyCommands = map[string]bool{
	"clear": true, "cost": true, "keybindings-help": true, "login": true, "logout": true,
	"output-style:new": true, "release-notes": true, "todos": true, "mcp": true,
}

var whitespace = regexp.MustCompile(`\s`)

// claudeCommandsFromInit returns nil when the reply carries no command list.
func claudeCommandsFromInit(raw json.RawMessage) []acp.AvailableCommand {
	var parsed struct {
		Commands []struct {
			Name         string          `json:"name"`
			Description  string          `json:"description"`
			ArgumentHint json.RawMessage `json:"argumentHint"`
		} `json:"commands"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.Commands == nil {
		return nil
	}
	seen := map[string]bool{}
	out := make([]acp.AvailableCommand, 0, len(parsed.Commands))
	for _, c := range parsed.Commands {
		name := strings.TrimSpace(c.Name)
		if strings.HasSuffix(name, " (MCP)") {
			name = "mcp:" + strings.TrimSuffix(name, " (MCP)")
		}
		if name == "" || claudeTerminalOnlyCommands[name] || whitespace.MatchString(name) || seen[name] {
			continue
		}
		seen[name] = true
		cmd := acp.AvailableCommand{Name: name, Description: strings.TrimSpace(c.Description)}
		if hint := argumentHint(c.ArgumentHint); hint != "" {
			cmd.Input = &acp.AvailableCommandInput{Hint: hint}
		}
		out = append(out, cmd)
	}
	return out
}

// argumentHint accepts the CLI's hint as a string or a list of words.
func argumentHint(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return strings.TrimSpace(strings.Join(list, " "))
	}
	return ""
}
