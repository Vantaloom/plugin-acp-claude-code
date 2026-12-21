import {
  createAcpAgentPlugin,
  createLobeAgentBrandIcon,
  LobeBrandIcons,
} from "@vantaloom/plugin-sdk";

const ClaudeCodeBrandIcon = createLobeAgentBrandIcon(
  LobeBrandIcons.ClaudeCode,
  "ClaudeCodeBrandIcon"
);

function resolveClaudeCodePoolEffort(modelId) {
  const mid = String(modelId || "").trim().toLowerCase();
  if (mid.includes("claude-3-haiku") || mid.includes("claude-3-5-haiku")) {
    return { levels: [] };
  }
  if (mid.includes("haiku")) {
    return { levels: ["low", "medium", "high"], defaultLevel: "medium" };
  }
  if (mid.includes("opus-4-6") || mid.includes("sonnet-4-6")) {
    return { levels: ["low", "medium", "high", "max"], defaultLevel: "high" };
  }
  if (mid.includes("claude-3-7") || mid.includes("opus-4-0") || mid.includes("sonnet-4-0")) {
    return { levels: ["low", "medium", "high"], defaultLevel: "medium" };
  }
  return {
    levels: ["low", "medium", "high", "xhigh", "max"],
    defaultLevel: "high",
  };
}

export default createAcpAgentPlugin({
  runtimeId: "claude-code",
  directProtocol: "anthropic-messages",
  pluginId: "official.acp-claude-code",
  defaultName: "Claude Code",
  order: 17,
  description:
    "Claude Code ACP 独立适配器插件（official.acp-claude-code）：停用或卸载时同步撤下专属设置页、默认模型图标、原生 auto 权限映射与思考档位声明。",
  brandIcon: ClaudeCodeBrandIcon,
  defaultModelIcon: LobeBrandIcons.Claude,
  supportsNativeAutoPermission: true,
  supportsHostAutoMode: true,
  subagentModels: {
    mode: "list",
    supportsInheritSwitch: true,
  },
  resolvePoolEffort: resolveClaudeCodePoolEffort,
});
