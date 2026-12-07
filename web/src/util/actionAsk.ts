// 老行动里的提问怎么说成人话（汇流 DC-1 从 ActionCenterView 抽出）：行动中心的时间线与「等你决定」里的卡共用这一份，
// 两处各写一份，迟早有一处漏掉新码。
//
// 云鸢自己发的问只给码，句子在界面这边组；领队和执行体自己写的问话保持原文——那是它们说的话，翻译它等于篡改。
import { t, type MessageKey } from '../i18n'

// 领队叫不动时那几个固定选项：服务端按原文认，界面按当前语言显示。
// 🔴 认不出的选项**原样显示**——执行智能体自己写的选项走的正是这条路，
// 而回传给服务端的永远是原文，不是这里翻出来的话。
const DECISION_OPTION_KEYS: Record<string, MessageKey> = {
  再试一次: 'actionCenter.decision.retry',
  想浅一点再试一次: 'actionCenter.decision.retryShallower',
  结束这个行动: 'actionCenter.decision.endAction',
}

export function decisionOptionLabel(option: string): string {
  const key = DECISION_OPTION_KEYS[option.trim()]
  return key ? t(key) : option
}


export const WORK_ORDER_REASON_KEYS: Record<string, MessageKey> = {
  worker_session_missing: 'actionCenter.workOrderReason.sessionEnded',
  worker_pty_ended_without_current_report: 'actionCenter.workOrderReason.sessionEnded',
  claim_fence_lost: 'actionCenter.workOrderReason.claimLost',
  // 返工次数用完、云鸢不再自动重来的那一种：为什么轮到人，用户有权知道。
  rework_exhausted: 'actionCenter.workOrderReason.reworkExhausted',
  // 🔴 无人值守执行失败的稳定码，一条都不能少。
  //
  // 少一条就掉进下面那句兜底——「请查看会话后决定下一步」。而无人值守**根本没有会话**：
  // 那句话把用户指向一个不存在的地方，比什么都不说更糟。
  // 超时那一条尤其要说清楚「工作区里可能留着没提交的改动」：
  // 2026-08-28 实拍就是撞满 30 分钟被砍、worktree 里躺着 10 处改动而系统只字未提。
  unattended_timeout: 'actionCenter.workOrderReason.unattendedTimeout',
  unattended_target_unreachable: 'actionCenter.workOrderReason.unattendedUnreachable',
  unattended_scope_denied: 'actionCenter.workOrderReason.unattendedScopeDenied',
  unattended_machine_kind: 'actionCenter.workOrderReason.unattendedMachineKind',
  unattended_bad_shape: 'actionCenter.workOrderReason.unattendedBadShape',
  unattended_stopped: 'actionCenter.workOrderReason.unattendedStopped',
  unattended_not_started: 'actionCenter.workOrderReason.unattendedNotStarted',
  unattended_report_lost: 'actionCenter.workOrderReason.unattendedReportLost',
  unattended_failed: 'actionCenter.workOrderReason.unattendedFailed',
}

// 认得的原因码才翻成话；认不得的给空串，由调用方决定省掉那一句，而不是漏一个内部码出去。
function knownWorkOrderReasonLabel(reason: string): string {
  const key = WORK_ORDER_REASON_KEYS[reason.trim()]
  return key ? t(key) : ''
}

// 动作面按码查名字。
//
// 🔴 认不出的码**不显示**，不回落原文：`destructive` / `action_scopes` 这类内部串
// 出现在界面上就是缺陷（红线）。一个都认不出时用那句通用的，句子仍然读得通。
const scopeNameKeys: Record<string, MessageKey> = {
  readOnly: 'actionCenter.scope.readOnly',
  workspaceWrite: 'actionCenter.scope.workspaceWrite',
  vcsPush: 'actionCenter.scope.vcsPush',
  release: 'actionCenter.scope.release',
  production: 'actionCenter.scope.production',
  credentials: 'actionCenter.scope.credentials',
  destructive: 'actionCenter.scope.destructive',
}

function scopeNamesText(raw?: string): string {
  const names = (raw ?? '')
    .split(',')
    .map((code) => code.trim())
    .filter(Boolean)
    .map((code) => scopeNameKeys[code])
    .filter((key): key is MessageKey => !!key)
    .map((key) => t(key))
  if (!names.length) return t('actionCenter.scope.unknown')
  return names.join(t('actionCenter.scopeJoin'))
}

// 调用方声明的关键动作按码查名字。
//
// 🔴 与上面那份**不是**同一张表：这一组是调用方的词（这一步要做什么），上面那组是云鸢
// 排计划时的词（这一步会动到什么）。merge / release / promote 在云鸢内部落同一个动作面，
// 对用户却是三件不同的事——共用一张表就会把「合并」说成「发布」。
//
// 认不出的码同样**不显示**、不回落原文：`merge` / `promote` 这类内部串漏到界面上就是缺陷。
const criticalActionNameKeys: Record<string, MessageKey> = {
  merge: 'actionCenter.criticalAction.merge',
  release: 'actionCenter.criticalAction.release',
  promote: 'actionCenter.criticalAction.promote',
  production: 'actionCenter.criticalAction.production',
  credentials: 'actionCenter.criticalAction.credentials',
  destructive: 'actionCenter.criticalAction.destructive',
}

function criticalActionNamesText(raw?: string): string {
  const names = (raw ?? '')
    .split(',')
    .map((code) => code.trim())
    .filter(Boolean)
    .map((code) => criticalActionNameKeys[code])
    .filter((key): key is MessageKey => !!key)
    .map((key) => t(key))
  return names.join(t('actionCenter.scopeJoin'))
}

// 关键变更那条授权请求：按**服务端给全了哪几个参数**挑句子。
//
// 🔴 缺一个参数就换一条，绝不让 `{machine}` 这样的占位符漏到界面上——
// 插值对缺失的键原样保留（见 i18n/index.ts 的 interpolate），那正是它会漏出来的路。
function approvalAskKey(params: Record<string, string>, declared: boolean): string {
  // 调用方说清了这一步会做哪些关键动作时，走另一组句子：
  // 说的是**这一步实际要做的事**（「要在 Linux 的 /home/… 上做：合并代码、发布新版本」），
  // 而不是拿 destructive 档的通用举例概括。没有声明时逐字沿用原来那四条。
  const suffix = declared ? '.declared' : ''
  if (!params.step) return 'action.approve.critical' + suffix + '.plain'
  if (!params.machine) return 'action.approve.critical' + suffix + '.stepOnly'
  if (!params.workspace) return 'action.approve.critical' + suffix + '.noWorkspace'
  return 'action.approve.critical' + suffix
}

// askText / askOptions：云鸢自己发的问只给码，句子在界面这边组；
// 领队和执行体自己写的问话保持原文——那是它们说的话，翻译它等于篡改。
export function askText(payload: { question?: string; questionCode?: string; questionParams?: Record<string, string> }): string {
  const code = (payload.questionCode ?? '').trim()
  if (code === 'action.approve.critical') {
    // 动作面从码翻成话，nodeId 这类回查用的参数**不进句子**。
    const params = payload.questionParams ?? {}
    // 🔴 判据是「翻得出话来的声明」，不是「参数在不在」：服务端给了 actions 但一个码都
    // 认不出时（更旧的界面遇上更新的词表），走原来那组句子仍然读得通，而带声明那组会
    // 落下一个空冒号。宁可说得笼统一点，也不能在卡片上留一句半截话。
    const actionNames = criticalActionNamesText(params.actions)
    const rendered = t(('actionCenter.ask.' + approvalAskKey(params, !!actionNames)) as MessageKey, {
      step: params.step ?? '',
      machine: params.machine ?? '',
      workspace: params.workspace ?? '',
      scopeNames: scopeNamesText(params.scopes),
      actionNames,
    })
    if (!rendered.startsWith('actionCenter.')) {
      // 🔴 同一步被重问时，先如实说清「上一次批准的那一次没做成」。
      //
      // 授权是用掉即作废的（设计如此）。但用户明明点过「我批准」，现在同一步又弹一次
      // 请求——不说为什么，他只会觉得这东西在骗他。而「做不到就如实说，绝不静默丢」
      // 正是这个仓的红线。
      if (params.retry === '1') {
        const prefix = t('actionCenter.ask.action.approve.critical.retry')
        if (!prefix.startsWith('actionCenter.')) return prefix + rendered
      }
      return rendered
    }
  }
  if (code === 'action.wait.blocked.step') {
    // 点名是哪一步、为什么没做成。原因是稳定码，认得的翻成话，认不得的不硬凑。
    const params = payload.questionParams ?? {}
    const reason = knownWorkOrderReasonLabel(params.failure ?? '')
    const key = (reason
      ? 'actionCenter.ask.action.wait.blocked.stepReason'
      : 'actionCenter.ask.action.wait.blocked.step') as MessageKey
    const rendered = t(key, { n: params.n ?? '', step: params.step ?? '', reason })
    if (rendered !== key) return rendered
  }
  if (code) {
    const key = ('actionCenter.ask.' + code) as MessageKey
    const rendered = t(key, payload.questionParams)
    // 兜底是硬要求：文案键漏出到界面上是缺陷（红线）。查不到就回落原文。
    if (rendered !== key) return rendered
  }
  return payload.question ?? ''
}

export function askOptions(payload: { options?: string[]; optionCodes?: string[] }): string[] {
  const codes = payload.optionCodes ?? []
  if (codes.length) {
    return codes.map((code) => {
      const key = ('actionCenter.ask.' + code) as MessageKey
      const rendered = t(key)
      return rendered === key ? code : rendered
    })
  }
  return payload.options ?? []
}

// answerValueFor：回给服务端的答复。有码就回码——服务端按码判，不必猜是哪种语言。
export function answerValueFor(payload: { optionCodes?: string[] }, index: number): string | null {
  const codes = payload.optionCodes ?? []
  return index >= 0 && index < codes.length ? codes[index] : null
}

// answerText：把已经答过的那句话显示成人话。
//
// 🔴 存的是码、显示的是话，这两件事此前只做了一半：按钮那处（askOptions）查了表，
// 用户答完之后的回执**直接把码插进了句子**——2026-08-29 生产实拍，
// 时间线上留着一行「你回复了「action.wait.end」」。而回执才是长期留在时间线上、
// 被反复看到的那一屏。
//
// 走的是与 askOptions 完全同一张码表，查不到就回落原文：用户自己打的字本来就该原样显示。
export function answerText(payload: { answer?: string }): string {
  const answer = (payload.answer ?? '').trim()
  if (!answer) return ''
  const key = ('actionCenter.ask.' + answer) as MessageKey
  const rendered = t(key)
  return rendered === key ? answer : rendered
}
