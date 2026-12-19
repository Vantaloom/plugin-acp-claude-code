package main

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
	"vantaloom.dev/sdk/go/harness"
)

func compileAdapterProfileForTest(t *testing.T, desc *acphostv1.AgentRuntimeDescriptor) *harness.ToolAssimilationProfile {
	t.Helper()
	var rules []harness.ToolAssimilationRule
	for _, pr := range desc.GetToolAssimilationRules() {
		var trait harness.ToolTrait
		switch pr.GetTrait() {
		case acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_MCP_RESOURCE:
			trait = harness.ToolTraitMCPResource
		case acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_TOOL_CATALOG_SEARCH:
			trait = harness.ToolTraitCatalogSearch
		case acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_WEB_SEARCH:
			trait = harness.ToolTraitWebSearch
		case acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_FREEFORM_PATCH:
			trait = harness.ToolTraitFreeformPatch
		}
		var disp harness.SubagentDispatchMode
		switch pr.GetSubagentDispatch() {
		case acphostv1.SubagentDispatchMode_SUBAGENT_DISPATCH_MODE_CALL_BOUND:
			disp = harness.SubagentDispatchCallBound
		case acphostv1.SubagentDispatchMode_SUBAGENT_DISPATCH_MODE_DETACHED:
			disp = harness.SubagentDispatchDetached
		}
		rules = append(rules, harness.ToolAssimilationRule{
			NativeNames:      pr.GetNativeNames(),
			FlowKind:         pr.GetFlowKind(),
			ActionLabel:      pr.GetActionLabel(),
			ACPKind:          pr.GetAcpKind(),
			CanonicalTool:    pr.GetCanonicalTool(),
			Trait:            trait,
			SubagentDispatch: disp,
		})
	}
	return harness.NewToolAssimilationProfile(desc.GetMcpMountPrefixes(), rules)
}

func TestClaudeCodeAdapterDeclaresNativeToolAssimilation(t *testing.T) {
	h := adapterkit.NewHandler(claudeCodeAdapterSpec())
	res, err := h.DescribeAdapter(context.Background(), connect.NewRequest(&acphostv1.DescribeAdapterRequest{}))
	if err != nil {
		t.Fatalf("DescribeAdapter: %v", err)
	}
	p := compileAdapterProfileForTest(t, res.Msg.GetRuntime())

	cases := []struct {
		tool     string
		wantKind string
		wantVerb string
		wantDisp harness.SubagentDispatchMode
	}{
		{"TodoWrite", "plan", "计划", harness.SubagentDispatchNone},
		{"EnterPlanMode", "plan", "计划", harness.SubagentDispatchNone},
		{"AskUserQuestion", "plan-question", "提问", harness.SubagentDispatchNone},
		{"TaskOutput", "tool", "查看输出", harness.SubagentDispatchNone},
		{"TaskStop", "tool", "杀掉进程", harness.SubagentDispatchNone},
		{"Agent", "subagent", "子代理", harness.SubagentDispatchCallBound},
		{"Task", "subagent", "子代理", harness.SubagentDispatchCallBound},
		{"Skill", "skill", "技能", harness.SubagentDispatchNone},
		{"Read", "read", "读取", harness.SubagentDispatchNone},
		{"WebFetch", "read", "读取", harness.SubagentDispatchNone},
		{"ReadMcpResourceTool", "read", "读取", harness.SubagentDispatchNone},
		{"Glob", "search", "搜索", harness.SubagentDispatchNone},
		{"Grep", "search", "搜索", harness.SubagentDispatchNone},
		{"WebSearch", "search", "搜索", harness.SubagentDispatchNone},
		{"ToolSearch", "search", "搜索", harness.SubagentDispatchNone},
		{"Edit", "change", "编辑", harness.SubagentDispatchNone},
		{"MultiEdit", "change", "编辑", harness.SubagentDispatchNone},
		{"Write", "change", "编辑", harness.SubagentDispatchNone},
		{"Bash", "tool", "运行", harness.SubagentDispatchNone},
		{"PowerShell", "tool", "运行", harness.SubagentDispatchNone},
		// L81: deferred-pool and gated tools on existing rows.
		{"ProposeGoal", "plan", "目标", harness.SubagentDispatchNone},
		{"SetGoal", "plan", "目标", harness.SubagentDispatchNone},
		{"GetGoal", "tool", "查看目标", harness.SubagentDispatchNone},
		{"PauseGoal", "tool", "暂停目标", harness.SubagentDispatchNone},
		{"ScheduleWakeup", "tool", "定时", harness.SubagentDispatchNone},
		{"CronCreate", "tool", "定时", harness.SubagentDispatchNone},
		{"CronDelete", "tool", "取消定时", harness.SubagentDispatchNone},
		{"CronList", "tool", "查看定时", harness.SubagentDispatchNone},
		{"Monitor", "tool", "监视", harness.SubagentDispatchNone},
		{"SendMessage", "subagent", "子代理", harness.SubagentDispatchNone},
		{"Workflow", "subagent", "编排", harness.SubagentDispatchNone},
		{"EnterWorktree", "tool", "工作树", harness.SubagentDispatchNone},
		{"ExitWorktree", "tool", "工作树", harness.SubagentDispatchNone},
		{"PushNotification", "tool", "通知", harness.SubagentDispatchNone},
		{"RemoteTrigger", "tool", "云端触发", harness.SubagentDispatchNone},
		{"RefreshMcpTools", "tool", "刷新 MCP", harness.SubagentDispatchNone},
		{"ReportFindings", "tool", "审查结果", harness.SubagentDispatchNone},
		{"ReadMcpResourceDirTool", "read", "读取", harness.SubagentDispatchNone},
	}
	for _, tc := range cases {
		fk, al, _, _, _ := harness.ClassifyToolWithProfile(p, tc.tool, "", "")
		if fk != tc.wantKind || al != tc.wantVerb {
			t.Fatalf("%s: got %s/%s, want %s/%s", tc.tool, fk, al, tc.wantKind, tc.wantVerb)
		}
		if got := p.SubagentDispatchModeOf(tc.tool); got != tc.wantDisp {
			t.Fatalf("%s: dispatch mode = %v, want %v", tc.tool, got, tc.wantDisp)
		}
	}
}
