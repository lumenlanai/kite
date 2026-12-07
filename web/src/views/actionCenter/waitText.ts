import { t, type MessageKey } from '../../i18n'
import { clockTime } from './timeText'

// 这场行动为什么停着。
//
// 🔴 按**码**查话。relay 那边没有「账号语言」这个概念，它回的是稳定原因码；
// 此前这里直接把服务端那句中文原样贴上来，英文界面于是会冒出一整句中文。
// 认不出的码回落到服务端给的那句——比空着强，但它只是兜底，不是主路。
//
// 码 → 那一句话。提到模块级是为了让主句（waitHeadline）与附注共用同一张表：
// 共用映射可避免列表摘要和详情对同一等待原因显示不同文案。
const waitReasonKeys: Record<string, MessageKey> = {
  slots_taken: 'actionCenter.waitReason.slots_taken',
  concurrency_limit: 'actionCenter.waitReason.concurrency_limit',
  agent_quota: 'actionCenter.waitReason.agent_quota',
  start_cooldown: 'actionCenter.waitReason.start_cooldown',
  machine_offline: 'actionCenter.waitReason.machine_offline',
  outside_schedule: 'actionCenter.waitReason.outside_schedule',
  agent_unavailable: 'actionCenter.waitReason.agent_unavailable',
  target_denied: 'actionCenter.waitReason.target_denied',
  no_report_channel: 'actionCenter.waitReason.no_report_channel',
  // 「交不回结果」与「做不了只读的活」是两件事：前者要换一家来交报告，
  // 后者只影响只读的步骤。混用会让用户以为这一家整个不能用。
  read_only_unsupported: 'actionCenter.waitReason.read_only_unsupported',
  workspace_unreachable: 'actionCenter.waitReason.workspace_unreachable',
  // 工作区被本行动的另一步占着：这与「没有空闲名额」是两件事，
  // 混在一起会把用户指向调大并发额度——一个对这把锁完全无效的旋钮。
  workspace_busy: 'actionCenter.waitReason.workspace_busy',
  no_eligible_target: 'actionCenter.waitReason.no_eligible_target',
  // 额度四码各说各的：该调阈值、该等刷新、该查登录、该拍板，处置完全不同。
  agent_quota_threshold: 'actionCenter.waitReason.agent_quota_threshold',
  agent_quota_stale: 'actionCenter.waitReason.agent_quota_stale',
  agent_quota_unavailable: 'actionCenter.waitReason.agent_quota_unavailable',
  agent_quota_decision: 'actionCenter.waitReason.agent_quota_decision',
  // 等下去不会变好的那两条。
  needs_human: 'actionCenter.waitReason.needs_human',
  scope_not_granted: 'actionCenter.waitReason.scope_not_granted',
  // 电脑被标成环境机 / 生产机：不是授权问题，要换一台开发机或改电脑的用途。
  machine_kind_not_dispatchable: 'actionCenter.waitReason.machine_kind_not_dispatchable',
  // 还有步骤没做完、却一步都开不了工：它们等的那一步没做成。
  // 这条同样「等下去不会变好」，问话给的是「换个方式办」而不是「继续等」。
  blocked_dependency: 'actionCenter.waitReason.blocked_dependency',
}

function waitReasonText(reason: string): string {
  const key = waitReasonKeys[reason]
  return key ? t(key) : ''
}

// 执行体没等到答复：能算出它等了多久就说出来（提问时刻到它自己声明的截止时刻）。
export function askGaveUpBody(event: { createdAt: string; payload: { expiresAt?: string } }): string {
  const started = Date.parse(event.createdAt)
  const expires = event.payload.expiresAt ? Date.parse(event.payload.expiresAt) : NaN
  if (Number.isFinite(started) && Number.isFinite(expires) && expires > started) {
    return t('actionCenter.flow.askGaveUpWaited', { seconds: Math.round((expires - started) / 1000) })
  }
  return t('actionCenter.flow.askGaveUpBody')
}

// permanentWaitReason：这一条等下去有没有意义。与 relay 的 actionResourceWaitIsPermanent 一一对应。
// waitHeadline 是「这场行动为什么停着」最显眼的那一句。
//
// 🔴 顺序是：认得出真因就用真因当主句，认不出才回落到通用句。
// 永久性的那两条自带「等下去不会自己变好，需要你来处理」，不再补自愈尾句——
// 补了就是骗人。临时的那些后面接一句「条件恢复后会自动接着做」，
// 因为它们确实会自愈，用户读完该知道自己不必守在这里。
export function waitHeadline(reason?: string): string {
  const key = (reason ?? '').trim()
  // 🔴 needs_human 不再走「等下去不会自己变好」那句。
  //
  // 它此前与 scope_not_granted 同属「永久阻塞」，因为关键变更在派发前一律被硬拒。
  // 现在它是一条授权流程：上面那条请求正等着回答，批准之后领队会亲自把这一步做完。
  // 继续说「等下去不会自己变好，需要你来处理」是**假话**——它恰恰会因为你的一次点击
  // 而继续往下走，而那句话只会把人推向「换个方式办」或「结束这个行动」。
  if (key === 'needs_human') return t('actionCenter.waitReason.needs_human')
  if (permanentWaitReason(key)) {
    // 🔴 认得出真因就用真因：通用那句「等下去不会自己变好」是对的，
    // 但它把「差在哪」抹掉了——用户要判断的正是那件事（换台机器？去装一下？谁来定夺？）。
    // 认不出才回落到通用句；**永远不补那句「条件恢复后会自动接着做」**，那是假话。
    return waitReasonText(key) || t('actionCenter.waitingBlockedBody')
  }
  const cause = waitReasonText(key)
  if (!cause) return t('actionCenter.waitingResourceBody')
  return cause + ' ' + t('actionCenter.waitingResourceResume')
}

/**
 * 这一条「等下去会不会变好」。
 *
 * 🔴 这张表与 relay 的 `actionResourceWaitIsPermanent` 是**同一份判据的两处副本**，
 * 少一条就会在界面上变成一句假话：2026-09-03 生产实拍，mac 上不存在那条路径
 * （workspace_unreachable），而界面写着「条件恢复后会自动接着做」——那台机器永远不会
 * 自己长出那个目录，用户照那句话等到的只有 24 张空工单。
 *
 * 改 relay 那一份时**必须同时改这里**；本文件的用例里有一条按码逐个断言的对照。
 */

/**
 * 这一条「等下去会不会变好」。
 *
 * 🔴 这张表与 relay 的 `actionResourceWaitIsPermanent` 是**同一份判据的两处副本**，
 * 少一条就会在界面上变成一句假话：2026-09-03 生产实拍，mac 上不存在那条路径
 * （workspace_unreachable），而界面写着「条件恢复后会自动接着做」——那台机器永远不会
 * 自己长出那个目录，用户照那句话等到的只有 24 张空工单。
 *
 * 改 relay 那一份时**必须同时改这里**；本文件的用例里有一条按码逐个断言的对照。
 */
export function permanentWaitReason(reason?: string): boolean {
  const key = (reason ?? '').trim()
  return key === 'needs_human' || key === 'scope_not_granted' || key === 'machine_kind_not_dispatchable' ||
    // 三条都要人动手：换一台机器 / 去设置里开 / 去那台机器上装。
    key === 'workspace_unreachable' || key === 'target_denied' || key === 'agent_unavailable' ||
    // 还有步骤没做完，却一步都开不了工——它们等的那一步没做成。
    key === 'blocked_dependency'
}

// 额度什么时候恢复：服务端给的是 Unix 秒，界面按用户所在时区说人话。
// 解析不了就返回空串——由调用方回落到不带时刻的那一句，绝不把一串数字摆出来。
export function quotaResumeText(raw: string): string {
  const seconds = Number.parseInt(raw, 10)
  if (!Number.isFinite(seconds) || seconds <= 0) return ''
  return clockTime(new Date(seconds * 1000).toISOString())
}
