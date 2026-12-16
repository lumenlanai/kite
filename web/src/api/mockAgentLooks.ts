// 与 /agents/supported 同口径的图标与动作登记（mock 没有接口）。
// 单独成文件：只想看一个组件的预览页不必为了这份登记载入整个示例数据。只在开发态加载，生产包里没有。
import { setAgentLooks } from '../util/agentDisplay'
import type { AgentMotion } from './supportedAgents'

export const agentMarkLooks: { vendor: string; icon?: string; iconMono?: boolean; motion?: AgentMotion }[] = [
  { vendor: 'claude-code', icon: 'claude-code', motion: 'bloom' }, { vendor: 'codex', icon: 'codex', iconMono: true, motion: 'spin' },
  { vendor: 'opencode', icon: 'opencode', iconMono: true }, { vendor: 'gemini-cli', icon: 'gemini-cli', motion: 'twinkle' },
  { vendor: 'antigravity', icon: 'antigravity' }, { vendor: 'deepseek-harness', icon: 'deepseek-harness', motion: 'sway' },
  { vendor: 'grok', motion: 'spin' }, { vendor: 'qwen-code', motion: 'spin' }, { vendor: 'copilot', motion: 'waddle' },
]

export function seedAgentMarkLooks(): void {
  setAgentLooks(agentMarkLooks)
}
