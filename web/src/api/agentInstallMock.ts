// 本地调试页（pnpm dev ?mockFleet=install）用的「编码工具」样本：七家首批各处在不同状态，另一台电脑是九家的长列表。
// 状态词表与 relay 快照一致（installState / installProgress / installReason / installSource），界面只读投影，不在这里下结论。
import type { SupportedAgent } from '../wire/view'

const MB = 1024 * 1024

function row(name: string, vendor: string, display: string, over: Partial<SupportedAgent>): SupportedAgent {
  return { name, vendor, display, installed: false, detection: 'probed', selfInstall: true, ...over }
}

// 七家各一种处境：已安装 / 可升级 / 安装中（有大小）/ 失败（可自动重试）/ 未安装 / 自己装的 / 安装中（没有大小）。
// fleet 决定 OpenCode 那一行的进度：install（42 MB / 98 MB）、installNoSize（还没有数字）、
// installDoneOnly（只知道已下载 5 MB，总量未知）、installComplete（下载完成、正在完成安装）。
const OPENCODE_PROGRESS: Record<string, SupportedAgent['installProgress']> = {
  install: { doneBytes: 42 * MB, totalBytes: 98 * MB },
  installNoSize: undefined,
  installDoneOnly: { doneBytes: 5 * MB, totalBytes: 0 },
  installComplete: { doneBytes: 98 * MB, totalBytes: 98 * MB },
}
export function installSceneBasic(nowMs: number, fleet = 'install'): SupportedAgent[] {
  return [
    row('claude', 'claude-code', 'Claude Code', { installed: true, version: '2.1.320', installVersion: '2.1.320', installSource: 'managed', installState: 'ready' }),
    row('codex', 'codex', 'Codex', { installed: true, version: '0.160.0', installVersion: '0.170.0', installSource: 'managed', installState: 'ready' }),
    row('opencode', 'opencode', 'OpenCode', { installState: 'preparing', installProgress: fleet in OPENCODE_PROGRESS ? OPENCODE_PROGRESS[fleet] : OPENCODE_PROGRESS.install, installVersion: '2.0.32' }),
    row('deepseek', 'deepseek-harness', 'DeepSeek', { installState: 'failed', installReason: 'download_failed', installRetryAt: nowMs + 4 * 60_000, installVersion: '0.1.0' }),
    row('kimi', 'kimi', 'Kimi Code', { installVersion: '1.4.0' }),
    row('qoder', 'qoder', 'Qoder', { installed: true, version: '1.1.85', installVersion: '1.1.85', installSource: 'self', installState: 'ready' }),
    row('copilot', 'copilot', 'GitHub Copilot CLI', { installState: 'preparing', installVersion: '1.0.69' }),
  ]
}

// 九家长列表：失败原因覆盖最长的几句，另有一个电脑上报的、界面不认识的原因码（必须落兜底）。
export function installSceneLong(): SupportedAgent[] {
  return [
    row('claude', 'claude-code', 'Claude Code', { installed: true, version: '2.0.9', installVersion: '2.1.320', installSource: 'self', installState: 'ready' }),
    row('codex', 'codex', 'Codex', { installState: 'failed', installReason: 'disk_space', installNeedBytes: 612 * MB, installVersion: '0.170.0' }),
    row('opencode', 'opencode', 'OpenCode', { installState: 'failed', installReason: 'integrity_mismatch', installVersion: '2.0.32' }),
    row('copilot', 'copilot', 'GitHub Copilot CLI', { installState: 'failed', installReason: 'brand_new_reason_code', installVersion: '1.0.69' }),
    row('qoder', 'qoder', 'Qoder', { installState: 'updateFailed', installed: true, version: '1.0.0', installReason: 'permission_denied', installVersion: '1.1.85', installSource: 'managed' }),
    row('kimi', 'kimi', 'Kimi Code', { installed: true, version: '1.4.0', installVersion: '1.4.0', installSource: 'managed', installState: 'ready' }),
    row('deepseek', 'deepseek-harness', 'DeepSeek', { installVersion: '0.1.0' }),
    row('sample-long-a', 'sample-long-a', 'Sample Coding Assistant With A Long Display Name', { installState: 'failed', installReason: 'lock_mismatch', installVersion: '3.0.0' }),
    row('sample-long-b', 'sample-long-b', 'Another Sample Tool With Quite A Long Name', { installed: true, version: '4.2.1', installVersion: '4.2.1', installSource: 'managed', installState: 'ready' }),
  ]
}
