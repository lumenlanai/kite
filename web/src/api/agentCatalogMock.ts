// 本地调试页（pnpm dev）用的安装表样本：七家首批 + 两家只在样本里凑「长列表」的（?mockFleet=install 才出现）。
import { config } from './config'
import type { AgentCatalogItem } from './agentCatalog'

const ALL = ['linux-x64', 'linux-arm64', 'darwin-x64', 'darwin-arm64', 'win-x64']

const base: AgentCatalogItem[] = [
  { vendor: 'claude-code', display: 'Claude Code', platforms: ALL, lockedVersion: '2.1.320', kind: 'archive', source: 'upstream' },
  { vendor: 'codex', display: 'Codex', platforms: ALL, lockedVersion: '0.170.0', kind: 'archive', source: 'mirror' },
  { vendor: 'opencode', display: 'OpenCode', platforms: ALL, lockedVersion: '2.0.32', kind: 'archive', source: 'mirror' },
  { vendor: 'copilot', display: 'GitHub Copilot CLI', platforms: ALL, lockedVersion: '1.0.69', kind: 'npm_tree', source: 'upstream' },
  { vendor: 'qoder', display: 'Qoder', platforms: ALL, lockedVersion: '1.1.85', kind: 'npm_tree', source: 'upstream' },
  { vendor: 'kimi', display: 'Kimi Code', platforms: ALL, lockedVersion: '1.4.0', kind: 'archive', source: 'mirror' },
  { vendor: 'deepseek-harness', display: 'DeepSeek', platforms: ALL, lockedVersion: '0.1.0', kind: 'archive', source: 'mirror' },
]

const extra: AgentCatalogItem[] = [
  { vendor: 'sample-long-a', display: 'Sample Coding Assistant With A Long Display Name', platforms: ALL, lockedVersion: '3.0.0', kind: 'archive', source: 'mirror' },
  { vendor: 'sample-long-b', display: 'Another Sample Tool With Quite A Long Name', platforms: ALL, lockedVersion: '4.2.1', kind: 'archive', source: 'mirror' },
]

// ?mockModel=opencodeV1NoPlatform：安装表里没有 Windows 版的 OpenCode（调试页那台电脑是 Windows），看 1.x 提示在「办法够不着」时不出现。
export function mockAgentCatalog(): AgentCatalogItem[] {
  const rows = config.mockFleet.startsWith('install') ? [...base, ...extra] : base
  if (config.mockModelMode !== 'opencodeV1NoPlatform') return rows
  return rows.map((it) => (it.vendor === 'opencode' ? { ...it, platforms: it.platforms.filter((p) => !p.startsWith('win-')) } : it))
}
