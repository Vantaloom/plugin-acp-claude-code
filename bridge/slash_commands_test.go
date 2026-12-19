package bridge

import "testing"

func TestClaudeCommandsFromInit(t *testing.T) {
	raw := []byte(`{"models":[],"commands":[
		{"name":"review","description":"Review a PR","argumentHint":"<pr>"},
		{"name":"clear","description":"Clear"},
		{"name":"deploy (MCP)","description":"From MCP","argumentHint":["env","region"]},
		{"name":"bad name","description":"x"},
		{"name":"review","description":"dup"}]}`)
	got := claudeCommandsFromInit(raw)
	if len(got) != 2 {
		t.Fatalf("commands = %+v", got)
	}
	if got[0].Name != "review" || got[0].Input == nil || got[0].Input.Hint != "<pr>" {
		t.Fatalf("review = %+v", got[0])
	}
	if got[1].Name != "mcp:deploy" || got[1].Input.Hint != "env region" {
		t.Fatalf("mcp = %+v", got[1])
	}
	if claudeCommandsFromInit([]byte(`{"models":[]}`)) != nil {
		t.Fatal("no command list should be nil")
	}
}
