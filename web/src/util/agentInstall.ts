// 设备页「编码工具」区：每台电脑 × 每家一行的安装状态投影。
//
// 唯一投影处：界面上的五态（未安装 / 安装中 / 已安装 / 可升级 / 失败）、该给哪个按钮、没装成时说哪句话，
// 全部从这里出。组件只渲染 installView() 的结果，不再自己读 installState / install / installReason。
//
// 事实来源是电脑上的云鸢程序上报的快照（relay 原样带进 supportedAgents），这里不下结论、不乐观改：
//   · 未安装 = 没装、也没在装；
//   · 安装中 = 正在准备 / 修复 / 升级，或请求已下发还没收到进度；
//   · 已安装 = 装好了，且已装版本不低于云鸢锁定的版本；
//   · 可升级 = 装好了，但已装版本低于锁定版本（用户自己装的那份低于锁定版本也算）；
//   · 失败 = 没装成，或升级没成功（旧版本继续可用）。
// 云鸢从不改动用户自己装的那一份：「改用云鸢维护的版本」只是另装一份受管的并以后用它。

import { platformInstallable, type AgentCatalogItem } from '../api/agentCatalog'
import { humanBytes } from './format'
import type { MessageKey } from '../i18n'
import type { Machine, SupportedAgent } from '../wire/view'

type InstallViewState = 'notInstalled' | 'installing' | 'installed' | 'updateAvailable' | 'failed'
type InstallAction = 'install' | 'update' | 'retry'

export interface InstallView {
  state: InstallViewState
  /** 现在用的那份的版本；没装为空。 */
  version: string
  /** 这台电脑会装的版本（锁定版本）；没报为空。 */
  lockedVersion: string
  /** 现在用的是用户自己装的那一份。 */
  selfInstalled: boolean
  /** 主按钮：电脑不在线、或正在安装时没有。 */
  action: InstallAction | null
  /** 自己装的、且不低于锁定版本：给「改用云鸢维护的版本」。 */
  offerManaged: boolean
  /** 云鸢管不了、只如实显示版本的一行（用户自己装的）：没有任何按钮。 */
  readOnly: boolean
  /**
   * 安装中且已经有下载量才有：total 为空串 = 总量未知（npm 那类），pct 为 null；
   * complete = 总量已知且下载完了、正在完成安装。还没有任何数字时为 null。
   */
  progress: { done: string; total: string; pct: number | null; complete: boolean } | null
  /** 失败时的一句话：永远是已登记的文案键，认不出的原因码落兜底。 */
  reasonKey: MessageKey | null
  /** 磁盘不够时还需要多少（已格式化）；其余为空。 */
  need: string
  /** 失败后云鸢会自动再试的时间（毫秒时间戳）；不会自动重试为 0。 */
  retryAt: number
}

// 原因码 → 文案键。没登记的码（含老版本电脑上报的）一律走 install.reason.fallback，界面不出现码本身。
const REASON_KEYS: Record<string, MessageKey> = {
  download_failed: 'install.reason.download_failed',
  permission_denied: 'install.reason.permission_denied',
  runtime_unavailable: 'install.reason.runtime_unavailable',
  node_missing: 'install.reason.runtime_unavailable',
  install_failed: 'install.reason.fallback',
  switch_failed: 'install.reason.fallback',
  disk_space: 'install.reason.disk_space',
  integrity_mismatch: 'install.reason.integrity_mismatch',
  self_check_failed: 'install.reason.self_check_failed',
  blocked_by_security: 'install.reason.blocked_by_security',
  platform_unsupported: 'install.reason.platform_unsupported',
  lock_mismatch: 'install.reason.lock_mismatch',
  daemon_upgrade: 'install.reason.daemon_upgrade',
}

function installReasonKey(code: string | undefined): MessageKey {
  return (code && REASON_KEYS[code]) || 'install.reason.fallback'
}

// 版本号按数字段比较（2.1.320 < 2.1.1000）；带 v 前缀、带预发布 / 构建后缀的只取数字段。
// 读不出数字的一律当「没法比」：返回 0，不据此说可升级。
function versionCompare(a: string, b: string): number {
  const nums = (s: string) => {
    const m = s.trim().replace(/^v/i, '').match(/^\d+(?:\.\d+)*/)
    return m ? m[0].split('.').map(Number) : null
  }
  const x = nums(a)
  const y = nums(b)
  if (!x || !y) return 0
  for (let i = 0; i < Math.max(x.length, y.length); i++) {
    const d = (x[i] ?? 0) - (y[i] ?? 0)
    if (d !== 0) return d < 0 ? -1 : 1
  }
  return 0
}

// 文案里的大小：42 MB 而不是 42.0 MB。
const sizeText = (n: number) => humanBytes(n).replace(/\.0(?= )/, '')

const BUSY_STATES = new Set(['preparing', 'repairing', 'updating'])
const FAILED_STATES = new Set(['failed', 'updateFailed'])

export function installView(agent: SupportedAgent, machine: Pick<Machine, 'online'>, manageable = true): InstallView {
  if (!manageable) {
    return { state: 'installed', version: agent.version ?? '', lockedVersion: '', selfInstalled: true, action: null, offerManaged: false, readOnly: true, progress: null, reasonKey: null, need: '', retryAt: 0 }
  }
  const version = agent.installed ? (agent.version ?? '') : ''
  const lockedVersion = agent.installVersion ?? ''
  const selfInstalled = agent.installed && agent.installSource === 'self'
  const online = machine.online

  const base = { version, lockedVersion, selfInstalled, offerManaged: false, readOnly: false, progress: null, reasonKey: null, need: '', retryAt: 0 }

  // 安装中：新字段（installState）优先；旧版电脑只有 install 三值。
  const busy = BUSY_STATES.has(agent.installState ?? '') || agent.install === 'requested' || agent.install === 'installing'
  if (busy) {
    const p = agent.installProgress
    let progress: InstallView['progress'] = null
    if (p && (p.totalBytes > 0 || p.doneBytes > 0)) {
      const known = p.totalBytes > 0
      progress = {
        done: sizeText(p.doneBytes),
        total: known ? sizeText(p.totalBytes) : '',
        pct: known ? Math.min(99, Math.floor((p.doneBytes * 100) / p.totalBytes)) : null,
        complete: known && p.doneBytes >= p.totalBytes,
      }
    }
    return { ...base, state: 'installing', action: null, progress }
  }

  if (FAILED_STATES.has(agent.installState ?? '') || agent.install === 'failed') {
    return {
      ...base,
      state: 'failed',
      action: online ? 'retry' : null,
      reasonKey: installReasonKey(agent.installReason),
      need: agent.installReason === 'disk_space' && agent.installNeedBytes ? sizeText(agent.installNeedBytes) : '',
      retryAt: agent.installRetryAt && agent.installRetryAt > 0 ? agent.installRetryAt : 0,
    }
  }

  if (!agent.installed) return { ...base, state: 'notInstalled', action: online ? 'install' : null }

  if (lockedVersion && version && versionCompare(version, lockedVersion) < 0) {
    return { ...base, state: 'updateAvailable', action: online ? 'update' : null }
  }
  return { ...base, state: 'installed', action: null, offerManaged: selfInstalled && online }
}

export interface InstallRow {
  key: string
  display: string
  agent: SupportedAgent
  /** 云鸢能装 / 升级的家为真；这台电脑上已装、云鸢管不了的家为假（只读行）。 */
  manageable: boolean
}

// 这台电脑「编码工具」里列哪几家：列表（弹框）与概括（右栏）读同一份。
// 有安装表就以安装表为准（顺序、展示名、这台电脑的系统能不能装）；读不到就用电脑上报的、标了能代装的那几家。
// 其余电脑上报已装的家（用户自己装的、云鸢管不了）排在后面作只读行；未装的不列。
// 电脑还没上报某一家（旧版电脑）时按「没装」补一行，点安装由对方回「需要先更新」。
export function installRows(machine: Pick<Machine, 'os' | 'supportedAgents'>, catalog: AgentCatalogItem[] | null): InstallRow[] {
  const reported = machine.supportedAgents ?? []
  const managed: InstallRow[] = catalog
    ? catalog
        .filter((it) => platformInstallable(it, machine.os))
        .map((it) => {
          const found = reported.find((a) => a.vendor === it.vendor)
          const agent: SupportedAgent = found ?? { name: it.vendor, vendor: it.vendor, display: it.display, installed: false }
          return { key: it.vendor, display: it.display || agent.display, agent: { ...agent, installVersion: agent.installVersion || it.lockedVersion }, manageable: true }
        })
    : reported.filter((a) => a.selfInstall).map((a) => ({ key: a.vendor, display: a.display, agent: a, manageable: true }))
  const listed = new Set(managed.map((r) => r.key))
  const readOnly = reported.filter((a) => a.installed && !listed.has(a.vendor)).map((a) => ({ key: a.vendor, display: a.display, agent: a, manageable: false }))
  return [...managed, ...readOnly]
}

export interface InstallSummary {
  /** 现在有可用版本的家数（含可升级的、含正在升级但旧版本还能用的）。 */
  installed: number
  update: number
  missing: number
  installing: number
  /** 只有 1 家正在安装时它的名字，其余为空。 */
  installingName: string
  failed: number
}

export function installSummary(items: { display: string; view: InstallView }[]): InstallSummary {
  const count = (pick: (v: InstallView) => boolean) => items.filter(({ view }) => pick(view)).length
  const installing = items.filter(({ view }) => view.state === 'installing')
  return {
    installed: count((v) => v.version !== '' || v.readOnly),
    update: count((v) => v.state === 'updateAvailable'),
    missing: count((v) => v.state === 'notInstalled'),
    installing: installing.length,
    installingName: installing.length === 1 ? installing[0]!.display : '',
    failed: count((v) => v.state === 'failed'),
  }
}

// 设备页「编码工具」区的锚点：设置弹框、新建会话里原来的「查看安装命令」都跳到这里。
export const INSTALL_SECTION_QUERY = 'tools'

export function installSectionLocation(machineId: string): { path: string; query: Record<string, string> } {
  return { path: '/devices', query: { machine: machineId, section: INSTALL_SECTION_QUERY } }
}
