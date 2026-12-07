import { type HeadlessCall } from '../../api/actionCenter'
import { t, type MessageKey } from '../../i18n'
import { clockTime } from './timeText'
import { splitMachinePayload } from './machinePayload'
import { parseJsonObject } from '../../util/jsonObject'

// 领队进度码 → 文案键。
//
// 🔴 这份映射是与 relay 之间的契约。**认不出的码一律不显示**：界面上宁可这一刻没有进度，
// 也不要把一个内部字符串摆给用户看。新增码要同时补 zh/en 两份文案，少一种就会有一侧界面
// 出现读不懂的话。
// 动作归类码 → 文案键。与 LEAD_PROGRESS_KEYS 同一条契约：
// 🔴 认不出的码一律不显示，**更不回落到动作原文**——那里可能是一整行 shell 命令。
const LEAD_ACTION_KEYS: Record<string, MessageKey> = {
  running: 'actionCenter.flow.action.running',
  reading_files: 'actionCenter.flow.action.reading',
  searching_code: 'actionCenter.flow.action.searching',
  editing_files: 'actionCenter.flow.action.editing',
}

const LEAD_PROGRESS_KEYS: Record<string, MessageKey> = {
  started: 'actionCenter.flow.progress.started',
  thinking: 'actionCenter.flow.progress.thinking',
  reading: 'actionCenter.flow.progress.reading',
  searching: 'actionCenter.flow.progress.searching',
  inspecting: 'actionCenter.flow.progress.inspecting',
  browsing: 'actionCenter.flow.progress.browsing',
  expanding: 'actionCenter.flow.progress.expanding',
  outlining: 'actionCenter.flow.progress.outlining',
  consulting: 'actionCenter.flow.progress.consulting',
}

/**
 * 领队说的那句话——**但它有时说的是那个 JSON 对象本身**。
 *
 * 🔴 2026-09-03 生产实拍：时间线上出现整段
 * `{"title":null,"objective":"…","noWorkNeeded":false,…,"nodes":[]}`，内部字段名一个不落地
 * 摆在用户面前。relay 那侧现在会把它挡掉，这里是**兜底**——「任何位置漏出内部字段都是缺陷」
 * 是本仓红线，一条路守不住就得有第二条。
 */

/**
 * 领队说的那句话——**但它有时说的是那个 JSON 对象本身**。
 *
 * 🔴 2026-09-03 生产实拍：时间线上出现整段
 * `{"title":null,"objective":"…","noWorkNeeded":false,…,"nodes":[]}`，内部字段名一个不落地
 * 摆在用户面前。relay 那侧现在会把它挡掉，这里是**兜底**——「任何位置漏出内部字段都是缺陷」
 * 是本仓红线，一条路守不住就得有第二条。
 */
function leadNoteText(raw?: string): string {
  const text = (raw ?? '').trim()
  // 🔴 机读载荷一律不摆出来：整段是 JSON 对象的直接丢；被截断的残片、夹在话里的载荷
  // 交给全页共用的载荷识别（splitMachinePayload），只留人话那一段。
  //
  // 此前只挡完整的 JSON 对象：目标机那头按 500 字截断再加省略号，截过的提案解析不了，
  // 就整段漏到了界面上（2026-09-05 生产实拍）。句子中间带 {project} 这类占位符的照常显示。
  if (parseJsonObject(text)) return ''
  return splitMachinePayload(text).human.trim()
}

// 这一刻它在做什么。没有进度就返回空串——那一行照旧只有「领队正在安排下一步」，
// 不填一句我们并不知道的话。
//
// 优先级：agent 自己说的话 > 正在执行的动作 > 阶段码。
// 前两者是**实时内容**，最后一个是阶段——阶段能一动不动地覆盖十分钟，
// 而用户要判断的恰恰是「它还活着吗」。有内容就显示内容。
export function runningCallProgress(call: HeadlessCall): string {
  const text = leadNoteText(call.noteText)
  if (text) return text
  // 🔴 动作这一档按**码**查话，绝不回落到原文。
  //
  // owner 2026-09-02 在生产界面上看到的是
  // `/bin/bash -lc "rg -n \"executeTool\\(|failureResult\\(|…"`，连转义符一起摆着。
  // 本仓红线是「界面上只出现用户能懂的话」，而紧挨着的 LEAD_PROGRESS_KEYS 注释早就写了
  // 「认不出的码一律不显示」——码那一档守住了，动作原文这一档整个漏了出去。
  const actionKey = call.noteActionKind ? LEAD_ACTION_KEYS[call.noteActionKind] : undefined
  if (actionKey) return t(actionKey)
  const key = call.noteCode ? LEAD_PROGRESS_KEYS[call.noteCode] : undefined
  return key ? t(key) : ''
}

// 领队走过的步子，按时间升序。
//
// 🔴 上面那个 runningCallProgress 只回答「此刻」。用户 2026-08-28 的原话：
// 「同步都不知道领队历史做了什么？状态应该流式向下滚」——那天领队一轮跑了 544 秒，
// 十分钟里界面上只有一行原地刷新的当前命令。这一段就是那一行下面能往回滚的过程。
//
// 每一步显示什么，与那一行同一条优先级：agent 说的话 > 正在执行的动作 > 阶段码。
// 认不出的码不显示——那是文案契约，不是内容。
export function runningCallSteps(call: HeadlessCall): { key: string; at: string; text: string }[] {
  const notes = call.notes ?? []
  const steps: { key: string; at: string; text: string }[] = []
  for (const note of notes) {
    const text = leadNoteText(note.text)
    // 与上面同一条规矩：动作按码查话，认不出就不显示，绝不回落原文。
    const actionKey = note.actionKind ? LEAD_ACTION_KEYS[note.actionKind] : undefined
    const key = note.code ? LEAD_PROGRESS_KEYS[note.code] : undefined
    const shown = text || (actionKey ? t(actionKey) : '') || (key ? t(key) : '')
    if (!shown) continue
    steps.push({ key: `${note.at}:${steps.length}`, at: clockTime(note.at), text: shown })
  }
  return steps
}

// 上一次为什么没成，按码查话。与 LEAD_PROGRESS_KEYS 同一条规矩：
// relay 只回码，这里说人话；区别是**这一句必须有兜底**——「上一次失败了」这件事本身
// 就值得说，认不出的码退到一句笼统但真实的话，绝不把 execution_failed 摆给用户看。
const LEAD_RETRY_REASON_KEYS: Record<string, MessageKey> = {
  timeout: 'actionCenter.flow.leadRetry.timeout',
  target_unavailable: 'actionCenter.flow.leadRetry.targetUnavailable',
  scope_denied: 'actionCenter.flow.leadRetry.scopeDenied',
  machine_kind_not_dispatchable: 'actionCenter.flow.leadRetry.machineKind',
  invalid_result_shape: 'actionCenter.flow.leadRetry.invalidShape',
  process_failed: 'actionCenter.flow.leadRetry.processFailed',
}

export function leadRetryReasonText(call: HeadlessCall): string {
  const code = (call.prevReason ?? '').trim()
  if (!code) return ''
  return t(LEAD_RETRY_REASON_KEYS[code] ?? 'actionCenter.flow.leadRetry.unknown')
}

/**
 * 这一刻它跑成什么样了：已用多久 / 最多多久 · 第几次 · 上一次怎么了。
 *
 * 🔴 为什么不能只有「已用多久」：有些 CLI 在跑的时候一个中间事件都不吐
 * （codex 的一次性调用即是，真机核实），那时上面那句进度永远是第一句。2026-08-22 生产上
 * 用户盯着「刚开始看这件事 · 已用 2m14s」等了三分钟，然后看着它归零成 2s——
 * 既不知道它还能跑多久，也不知道刚才那次已经废了。预算与第几次都是事实，照说。
 */

/** 把一段秒数说成人话。已用多久与还能跑多久共用它，两边的写法才不会长得不一样。 */
export function durationText(seconds: number): string {
  const total = Math.max(0, Math.round(seconds))
  if (total < 60) return `${total}s`
  const minutes = Math.floor(total / 60)
  // 整分钟就别拖一个 0s：「最多 10m」比「最多 10m 0s」像人话。
  if (minutes < 60) return total % 60 === 0 ? `${minutes}m` : `${minutes}m ${total % 60}s`
  return minutes % 60 === 0
    ? `${Math.floor(minutes / 60)}h`
    : `${Math.floor(minutes / 60)}h ${minutes % 60}m`
}

/** 「已用多久」。空串表示时间戳读不出来——那就什么都不说，不编一个 0s 出来。 */
