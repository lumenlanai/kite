import { CONV_FEATURE_PAGE_V1 } from '../wire/events'
import type { Machine, Session } from '../wire/view'
import { installView } from './agentInstall'

// 只有能提供对话记录的会话才挂载对话页。其它会话展示终端说明，避免发送无效的对话请求。
// 事实全部来自机群快照，不读事件流里可能残留的旧状态。
// 判据只写这一处：对话页核实过的智能体由 daemon 在对话能力里声明（conv.page.v1），没有终端的智能体与 relay 按承载判断同口径；
// CompanionTaskPanel 与测试都经这里，不各写各的。

/**
 * 这个会话的智能体在这台电脑上没有终端（只有对话页可看）：看 daemon 上报的能力 terminal，不看厂商名。
 * 旧版 daemon 没上报 terminal（缺失 ≠ false）：只在会话本身走结构化对话承载时才认，其余按「有终端」处理。
 */
export function noTerminalSession(
  session: Pick<Session, 'agent' | 'transport'> | null | undefined,
  machine: Pick<Machine, 'agents'> | null | undefined,
): boolean {
  if (!session) return false
  const info = machine?.agents?.find((a) => a.name === session.agent)
  if (info?.terminal !== undefined) return info.terminal === false
  return session.transport === 'acp'
}

/**
 * 这个会话该不该挂对话页（不含「轻松 / 极客」这层，那由调用方按使用方式再判）：
 * - 会话在运行，这台机器上这个智能体带有 daemon 上报的对话能力（旧版 daemon 没有这个字段）；
 * - 并且这个智能体的对话能力里带 conv.page.v1（对话页已核实，另要求机器在线），或这个智能体没有终端（电脑离线也挂，
 *   由对话页自己按码说「电脑不在线」，不掉回没有输入框的终端舞台）。
 *   旧版 daemon 不报这一位，由 relay 入库时按登记表补上，网页只认字段。
 * `supported:false` 是 daemon 的真实回答，照常挂载，由对话页自己说明。
 */
export function chatMountable(
  session: Pick<Session, 'running' | 'agent' | 'vendor' | 'transport'> | null | undefined,
  machine: Pick<Machine, 'online' | 'agents'> | null | undefined,
): boolean {
  if (!session?.running || !machine) return false
  const conversation = machine.agents.find((a) => a.name === session.agent)?.conversation
  if (!conversation) return false
  if (noTerminalSession(session, machine)) return true
  return machine.online && conversation.features?.includes(CONV_FEATURE_PAGE_V1) === true
}

/**
 * 这台电脑上的 OpenCode 是 1.x（对话能力原因码 version_unsupported），**并且**设备页的「编码工具」里能给它换成云鸢维护的版本：
 *   - installable：这台电脑的系统在云鸢的安装表里（调用方用 useAgentCatalog().installableHere 算好传进来）；
 *   - 安装行（supportedAgents 里这一家那一行）按 util/agentInstall 的唯一投影，此刻有一个把它换成云鸢维护版本的按钮
 *     （自己装的且低于锁定版本 = 升级；不低于 = 改用云鸢维护的版本）：电脑离线、正在装、装失败时没有，也就不提这个办法。
 * 两条缺一不可：提示只在这个办法真的点得到时才出现，不提一个做不到的办法。
 */
export function openCodeNeedsManaged(
  machine: Pick<Machine, 'online' | 'agents' | 'supportedAgents'> | null | undefined,
  agent: string,
  installable: boolean,
  reason?: string,
): boolean {
  if (!machine || !installable) return false
  const why = reason ?? machine.agents?.find((a) => a.name === agent)?.conversation?.reason
  if (why !== 'version_unsupported') return false
  const row = machine.supportedAgents?.find((a) => a.name === agent)
  if (!row) return false
  const v = installView(row, machine)
  return v.action === 'update' || v.offerManaged
}
