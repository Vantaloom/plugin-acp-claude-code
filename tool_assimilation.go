package main

import acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"

var claudeMCPMountPrefixes = []string{
	"mcp__vantaloom-harness__",
	"mcp__vantaloom_harness__",
	"mcp__vantaloom__",
}

var claudeToolAssimilationRules = []*acphostv1.NativeToolAssimilationRule{
	{
		NativeNames:   []string{"TodoWrite", "todo_write", "TaskCreate", "TaskUpdate", "TaskGet", "TaskList", "task_create", "task_update", "task_get", "task_list", "EnterPlanMode", "ExitPlanMode"},
		FlowKind:      "plan",
		ActionLabel:   "计划",
		AcpKind:       "think",
		CanonicalTool: "vantaloom_plan",
	},
	{
		// Goals (L81): ProposeGoal (its wire name may be SetGoal) sets one — a goal row, proposed while it asks the user.
		NativeNames:   []string{"ProposeGoal", "SetGoal"},
		FlowKind:      "plan",
		ActionLabel:   "目标",
		AcpKind:       "think",
		CanonicalTool: "vantaloom_goal",
	},
	{
		NativeNames: []string{"GetGoal"},
		FlowKind:    "tool",
		ActionLabel: "查看目标",
		AcpKind:     "other",
	},
	{
		NativeNames: []string{"PauseGoal"},
		FlowKind:    "tool",
		ActionLabel: "暂停目标",
		AcpKind:     "other",
	},
	{
		NativeNames: []string{"AskUserQuestion", "ask_user_question"},
		FlowKind:    "plan-question",
		ActionLabel: "提问",
		AcpKind:     "think",
	},
	{
		// /loop and cron (L81): the wait row, with the agent's reason or the schedule and its prompt.
		NativeNames:   []string{"ScheduleWakeup", "CronCreate"},
		FlowKind:      "tool",
		ActionLabel:   "定时",
		AcpKind:       "other",
		CanonicalTool: "vantaloom_wait",
	},
	{
		NativeNames:   []string{"CronDelete"},
		FlowKind:      "tool",
		ActionLabel:   "取消定时",
		AcpKind:       "other",
		CanonicalTool: "vantaloom_wait",
	},
	{
		NativeNames:   []string{"CronList"},
		FlowKind:      "tool",
		ActionLabel:   "查看定时",
		AcpKind:       "other",
		CanonicalTool: "vantaloom_wait",
	},
	{
		// Monitor watches a command's output (or a WebSocket): the command card under its own verb, not 「运行」 — the
		// call returns at once and the watcher runs on as a background task.
		NativeNames:   []string{"Monitor"},
		FlowKind:      "tool",
		ActionLabel:   "监视",
		AcpKind:       "execute",
		CanonicalTool: "vantaloom_exec",
	},
	{
		NativeNames: []string{"EnterWorktree", "ExitWorktree"},
		FlowKind:    "tool",
		ActionLabel: "工作树",
		AcpKind:     "other",
	},
	{
		NativeNames: []string{"PushNotification"},
		FlowKind:    "tool",
		ActionLabel: "通知",
		AcpKind:     "other",
	},
	{
		NativeNames: []string{"RemoteTrigger"},
		FlowKind:    "tool",
		ActionLabel: "云端触发",
		AcpKind:     "other",
	},
	{
		NativeNames: []string{"RefreshMcpTools"},
		FlowKind:    "tool",
		ActionLabel: "刷新 MCP",
		AcpKind:     "other",
	},
	{
		NativeNames: []string{"ReportFindings"},
		FlowKind:    "tool",
		ActionLabel: "审查结果",
		AcpKind:     "other",
	},
	{
		NativeNames:   []string{"TaskOutput", "BashOutput", "BashOutputTool", "AgentOutput", "AgentOutputTool"},
		FlowKind:      "tool",
		ActionLabel:   "查看输出",
		AcpKind:       "execute",
		CanonicalTool: "vantaloom_process_output",
	},
	{
		NativeNames:   []string{"TaskStop", "KillShell", "KillBash"},
		FlowKind:      "tool",
		ActionLabel:   "杀掉进程",
		AcpKind:       "execute",
		CanonicalTool: "vantaloom_process_kill",
	},
	{
		// Detached: the CLI runs sub-agents in the background unless told otherwise, so the call's result is not the
		// sub-agent's end. The bridge reports every end itself (bridge/subagent_frames.go).
		NativeNames:      []string{"Agent", "Task"},
		FlowKind:         "subagent",
		ActionLabel:      "子代理",
		AcpKind:          "think",
		SubagentDispatch: acphostv1.SubagentDispatchMode_SUBAGENT_DISPATCH_MODE_DETACHED,
	},
	{
		NativeNames: []string{"ListAgents", "list_agents", "SendMessage"},
		FlowKind:    "subagent",
		ActionLabel: "子代理",
		AcpKind:     "think",
	},
	{
		// Workflow runs a saved multi-agent workflow: orchestration, not one dispatch (L81).
		NativeNames: []string{"Workflow"},
		FlowKind:    "subagent",
		ActionLabel: "编排",
		AcpKind:     "think",
	},
	{
		NativeNames:   []string{"Skill", "use_skill"},
		FlowKind:      "skill",
		ActionLabel:   "技能",
		AcpKind:       "read",
		CanonicalTool: "vantaloom_skill",
	},
	{
		NativeNames:   []string{"Memory"},
		FlowKind:      "memory",
		ActionLabel:   "记忆",
		AcpKind:       "read",
		CanonicalTool: "vantaloom_memory",
	},
	{
		NativeNames:   []string{"LS", "list_dir", "list_directory"},
		FlowKind:      "read",
		ActionLabel:   "探索",
		AcpKind:       "read",
		CanonicalTool: "vantaloom_glob",
	},
	{
		NativeNames:   []string{"Read", "ReadFile", "read_file", "View", "NotebookRead", "notebook_read", "WebFetch", "web_fetch"},
		FlowKind:      "read",
		ActionLabel:   "读取",
		AcpKind:       "read",
		CanonicalTool: "vantaloom_read_file",
	},
	{
		NativeNames: []string{"ReadMcpResourceTool", "ReadMcpResource", "read_mcp_resource", "ListMcpResourcesTool", "ListMcpResources", "list_mcp_resources", "ReadMcpResourceDirTool"},
		FlowKind:    "read",
		ActionLabel: "读取",
		AcpKind:     "read",
		Trait:       acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_MCP_RESOURCE,
	},
	{
		NativeNames:   []string{"Glob", "file_search"},
		FlowKind:      "search",
		ActionLabel:   "搜索",
		AcpKind:       "search",
		CanonicalTool: "vantaloom_glob",
	},
	{
		NativeNames:   []string{"Grep", "ripgrep", "rg"},
		FlowKind:      "search",
		ActionLabel:   "搜索",
		AcpKind:       "search",
		CanonicalTool: "vantaloom_grep",
	},
	{
		NativeNames:   []string{"WebSearch", "web_search"},
		FlowKind:      "search",
		ActionLabel:   "搜索",
		AcpKind:       "search",
		CanonicalTool: "vantaloom_grep",
		Trait:         acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_WEB_SEARCH,
	},
	{
		NativeNames:   []string{"ToolSearch", "tool_search"},
		FlowKind:      "search",
		ActionLabel:   "搜索",
		AcpKind:       "search",
		CanonicalTool: "vantaloom_grep",
		Trait:         acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_TOOL_CATALOG_SEARCH,
	},
	{
		NativeNames:   []string{"Write", "WriteFile", "write_file", "create_file"},
		FlowKind:      "change",
		ActionLabel:   "编辑",
		AcpKind:       "edit",
		CanonicalTool: "vantaloom_write_file",
	},
	{
		NativeNames:   []string{"Edit", "MultiEdit", "multi_edit", "NotebookEdit", "notebook_edit", "str_replace_editor", "str_replace_based_edit_tool", "replace"},
		FlowKind:      "change",
		ActionLabel:   "编辑",
		AcpKind:       "edit",
		CanonicalTool: "vantaloom_edit_file",
	},
	{
		NativeNames:   []string{"Bash", "PowerShell", "pwsh", "sh", "cmd", "terminal"},
		FlowKind:      "tool",
		ActionLabel:   "运行",
		AcpKind:       "execute",
		CanonicalTool: "vantaloom_exec",
	},
}
