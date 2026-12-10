// 「没结束的会话」列表里的一行：设备页弹框与行动「设备」页签共用同一种行（components/MachineSessionList）。
// 两处的会话来源不同（弹框读服务端的未结束清单，页签读行动自己的会话），先各自整理成这一种形状再画。
import { t } from '../i18n'
import { stripAgentTitlePrefix } from './format'
import { agentModelLabel } from './modelLabel'
import { snapshotText } from './modelSnapshot'
import { SESSION_PURPOSE_MEMORY_GOVERN } from '../wire/events'
import type { UnfinishedSession } from '../api/machinePurposes'
import type { TerminalTarget } from '../wire/events'
import type { Session, UpgradeBlocker } from '../wire/view'

export interface SessionLine {
  id: string
  /** 第一行：这个会话在做的事。 */
  name: string
  /** 所属行动名；和第一行相同就不重复。 */
  action: string
  /** 「智能体 · 模型 · 深度」。 */
  agent: string
  startedAt?: string
  waiting: boolean
  /** 点一行能不能跳到这个会话的页面。 */
  navigable: boolean
  /** 能不能在这里结束它（有会话编号才行；发布任务这类没有）。 */
  endable: boolean
  /** 更新时的处境：正在工作 / 空闲，及更新后接回与否（服务端没带就不写，界面不猜）。 */
  activity?: 'working' | 'idle'
  afterUpdate?: 'auto_resume' | 'continue_later' | 'not_resumed'
  notResumedReason?: 'shell' | 'agent_cannot_continue' | 'action_role'
}

/** 终端会话的名字：设备名 / 主机名 / 「服务器名 · 远端用户」。不是终端会话（没有目标）返回空串。 */
export function terminalTargetLabel(target?: TerminalTarget): string {
  const name = target?.name?.trim() ?? ''
  if (!name) return ''
  return target!.kind === 'server' && target!.user ? `${name} · ${target!.user}` : name
}

interface Facts {
  id: string
  target?: TerminalTarget
  goal?: string
  title?: string
  workspace?: string
  agent: string
  shell?: boolean
  purpose?: string
  model?: string
  effort?: string
  /** 已经按快照说好的「模型 · 深度」（读不到写「模型未知」）；给了就不再用 model / effort 拼。 */
  options?: string
  action: string
}

// 依次取：交给它的任务 → 会话标题（自动标题「claude · 目录名」剥掉前缀后只剩目录名的不算）→
// 记忆整理 → 所属行动名 → 「还没有标题的对话」。不写目录名：同一个仓里开几个会话时，一列「myrepo」谁也分不清。
function headline(f: Facts): string {
  const where = terminalTargetLabel(f.target)
  if (where) return where
  const goal = f.goal?.trim().split('\n')[0]?.trim()
  if (goal) return goal
  const title = f.title?.trim() ? stripAgentTitlePrefix(f.title.trim(), f.agent) : ''
  const dir = (f.workspace ?? '').replace(/[/\\]+$/, '').split(/[/\\]/).pop() ?? ''
  if (title && title !== dir && title !== f.agent) return title
  if (f.purpose === SESSION_PURPOSE_MEMORY_GOVERN) return t('msl.memory')
  return f.action || t('msl.untitled')
}

function build(f: Facts, rest: Pick<SessionLine, 'startedAt' | 'waiting' | 'navigable'> & Partial<Pick<SessionLine, 'activity' | 'afterUpdate' | 'notResumedReason'>>): SessionLine {
  const name = headline(f)
  const opts = f.options ?? agentModelLabel(f.model, f.effort)
  return {
    id: f.id,
    name,
    action: f.action === name ? '' : f.action,
    agent: [f.shell ? t('newTerm.kindShell') : f.agent, opts].filter(Boolean).join(' · '),
    endable: true,
    ...rest,
  }
}

/** 行动自己的会话（行动「设备」页签）。 */
export function lineOfSession(s: Session, action = ''): SessionLine {
  return build(
    { id: s.id, target: s.target, goal: s.goal, title: s.title, workspace: s.workspace, agent: s.agent, shell: s.kind === 'shell', purpose: s.purpose, options: s.kind === 'shell' ? '' : snapshotText(s).label, action },
    { startedAt: s.startedAt, waiting: !!s.blocked, navigable: true },
  )
}

/** 服务端未结束清单里的一条；本地机群里有同一个会话时，用它补上「交给它的任务」这类清单没带的字。 */
export function lineOfUnfinished(u: UnfinishedSession, local?: Session): SessionLine {
  return build(
    {
      id: u.sessionId,
      target: local?.target,
      goal: local?.goal,
      title: u.title ?? local?.title,
      workspace: local?.workspace,
      agent: u.agent,
      shell: local?.kind === 'shell',
      purpose: local?.purpose,
      model: u.model,
      effort: u.effort,
      action: u.action?.codename ?? '',
    },
    {
      startedAt: u.startedAt,
      waiting: u.blockReason === 'awaiting_input',
      navigable: u.navigable,
      ...(u.activity ? { activity: u.activity } : {}),
      ...(u.afterUpdate ? { afterUpdate: u.afterUpdate } : {}),
      ...(u.notResumedReason ? { notResumedReason: u.notResumedReason } : {}),
    },
  )
}

/** 拦住更新的一项里服务端不认识的会话 / 发布任务：只能如实写它是什么，不能点进去。 */
export function lineOfBlocker(b: UpgradeBlocker): SessionLine {
  if (b.jobId && !b.sessionId) {
    return { id: `job:${b.jobId}`, name: t('msl.releaseJob'), action: '', agent: '', waiting: false, navigable: false, endable: false }
  }
  return { id: b.sessionId ?? '', name: t('msl.untitled'), action: '', agent: '', waiting: b.reason === 'awaiting_input', navigable: false, endable: !!b.sessionId }
}
