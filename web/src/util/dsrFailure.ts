// 本轮失败 / 就绪缺项 → 用户看到的「原因 + 下一步」。
// 只按云鸢错误码查 i18n 里的双语表；查不到一律落到 agent_error 那一句，界面上不出现码本身。
// 原始报错只在落到 agent_error 兜底时、放在可展开的「详情」里给前 200 字，不进正文。
import { dsrErrorMessages } from '../i18n/dsrErrors'
import { interpolate } from '../i18n'
import { messages } from '../i18n/messages'
import { SURFACE, surfaceCopy } from '@lumenlanai/kite-web/surface'
import { dsrUIEn, dsrUIZh } from '../i18n/dsrUI'
import { dsrUINextSteps, dsrUIRateLimitedIn } from '../i18n/dsrUIErrors'
import { DSR_ERROR_CODES, type DSRErrorCode } from '../wire/dsrRegistry'
import type { Locale } from '../i18n/messages'
import type { TurnFailure } from '../wire/events'
import { modelDisplayName } from './modelLabel'

const KNOWN = new Set<string>(DSR_ERROR_CODES)
const FALLBACK_CODE: DSRErrorCode = 'agent_error'

/** 认得的码原样返回；认不得（含空、旧版本新增的码）一律当 agent_error。 */
export function knownCode(code: string | undefined | null): DSRErrorCode {
  return code && KNOWN.has(code) ? (code as DSRErrorCode) : FALLBACK_CODE
}

/** 这一轮因账号用不了所选模型而结束（relay 给的码，带 model）：只在界面这一层认，不进云鸢错误码登记表。 */
const MODEL_NOT_AVAILABLE = 'model_not_available_for_account'
/** 一键使用的云电脑上「托管服务没连上模型」：同样只在界面这一层认，不进登记表。 */
const HOSTED_UNAVAILABLE = 'hosted_model_unavailable'
const HOSTED_CODES = new Set(['key_missing', 'agent_key_missing', 'container_channel_unavailable'])

/** 一键使用的云电脑上，缺密钥与托管通道不可用都说成同一句（没有密钥可填）；其余码原样返回。 */
export function hostedFailureCode(code: string, hosted: boolean): string {
  return hosted && HOSTED_CODES.has(code) ? HOSTED_UNAVAILABLE : code
}
/** 原始报错在「详情」里最多给多少字。 */
const DETAILS_MAX = 200

/** 这个码能不能被识别（用于「endReason 是不是云鸢失败码」的判断，不做兜底）。 */
export function isDsrCode(code: string | undefined | null): boolean {
  return !!code && (KNOWN.has(code) || code === MODEL_NOT_AVAILABLE)
}

/** 点一下能去哪：充值（外部）/ 填写密钥 / 更换密钥 / 更新这台电脑上的云鸢 / 重新检查 / 一键安装或更新运行环境。 */
export type DsrAction = 'resend' | 'topup' | 'fill_key' | 'replace_key' | 'update_machine' | 'recheck' | 'install_runtime' | 'manage_keytail' | 'assign_key'

const ACTION_OF: Partial<Record<DSRErrorCode, DsrAction>> = {
  agent_quota_exhausted: 'topup',
  quota_exhausted: 'topup',
  agent_auth_failed: 'replace_key',
  key_invalid: 'replace_key',
  agent_key_missing: 'fill_key',
  key_missing: 'fill_key',
  agent_key_presence_required: 'fill_key',
  key_presence_required: 'fill_key',
  key_sync_pending: 'manage_keytail',
  runtime_guard_unavailable: 'recheck',
  key_not_allowed: 'manage_keytail',
  daemon_update_required: 'update_machine',
  client_outdated: 'update_machine',
  check_unavailable: 'recheck',
  catalog_unavailable: 'recheck',
  runtime_missing: 'install_runtime',
  runtime_unsupported: 'install_runtime',
}

export interface DsrFailureView {
  code: DSRErrorCode | typeof MODEL_NOT_AVAILABLE | typeof HOSTED_UNAVAILABLE
  reason: string
  /** 下一步一句话；没有下一步为空串。 */
  next: string
  action: DsrAction | null
  /** 原始报错的前 200 字，只在「原因不明」兜底与「账号用不了这个模型」时有；其余为空串。 */
  details: string
}

function failureModel(failure: TurnFailure | undefined | null, labels?: Readonly<Record<string, string>> | null): string {
  // 轮结束原因码 model_not_available_for_account 带的模型名在失败视图顶层（failure.model）；没有就写「这个模型」。
  // 写显示名：有名字表用名字表，没有就去掉服务商前缀与数组写法，不把各家的原值写法摆给用户。
  const m = failure?.model
  return typeof m === 'string' ? modelDisplayName(m, labels) : ''
}

/** 原文：优先取 relay 带来的原生那一行（detail）；认不出的码才退到诊断信息 message。 */
function failureDetail(failure: TurnFailure | undefined | null, fallbackToMessage: boolean): string {
  const d = failure?.detail
  const raw = typeof d === 'string' && d.trim() ? d : fallbackToMessage ? (failure?.message ?? '') : ''
  return raw.trim().slice(0, DETAILS_MAX)
}

/** 厂商要求等待的秒数（毫秒取整进位）；没给或不合理为 0。 */
function retryAfterSeconds(failure: TurnFailure | undefined | null): number {
  const data = failure?.data as { failure?: { providerRetryAfterMs?: unknown } } | undefined
  const ms = data?.failure?.providerRetryAfterMs
  return typeof ms === 'number' && Number.isFinite(ms) && ms > 0 ? Math.ceil(ms / 1000) : 0
}

export function dsrFailureView(code: string | undefined | null, lang: Locale, failure?: TurnFailure | null, labels?: Readonly<Record<string, string>> | null): DsrFailureView {
  if (code === HOSTED_UNAVAILABLE) {
    const ui = lang === 'zh' ? dsrUIZh : dsrUIEn
    return { code: HOSTED_UNAVAILABLE, reason: ui['dsrUI.fail.hosted'], next: ui['dsrUI.fail.hostedNext'], action: 'resend', details: '' }
  }
  if (code === MODEL_NOT_AVAILABLE) {
    const ui = lang === 'zh' ? dsrUIZh : dsrUIEn
    const model = failureModel(failure, labels) || ui['dsrUI.fail.modelThis']
    return {
      code: MODEL_NOT_AVAILABLE,
      reason: interpolate(ui['dsrUI.fail.modelNotAvailable'], { model }),
      next: dsrUINextSteps.agent_error?.[lang] ?? '',
      action: null,
      details: failureDetail(failure, false),
    }
  }
  // 插件按码换文案（团队版没有「更新这台电脑上的云鸢」）：覆盖表有这个码或 '*' 兜底项就用它，action 为 null 就不出操作按钮。
  // '*' 兜底项只管「更新 / 安装运行环境」这一族（它们的默认下一步是一键更新）；其余失败原因照旧。
  const family = ACTION_OF[knownCode(code)]
  const over = surfaceCopy(SURFACE.dsrCopy, code ?? '', family === 'update_machine' || family === 'install_runtime')
  if (over) {
    const raw = (messages[lang] as Record<string, string>)[over.key] ?? (messages.zh as Record<string, string>)[over.key] ?? ''
    const text = over.vars ? interpolate(raw, over.vars) : raw
    return { code: knownCode(code), reason: text, next: '', action: over.action as DsrAction | null, details: '' }
  }
  const c = knownCode(code)
  const reason = (dsrErrorMessages[c] ?? dsrErrorMessages[FALLBACK_CODE])?.[lang] ?? ''
  let next = dsrUINextSteps[c]?.[lang] ?? ''
  if (c === 'agent_rate_limited') {
    const n = retryAfterSeconds(failure)
    if (n > 0) next = interpolate(dsrUIRateLimitedIn[lang], { n })
  }
  return { code: c, reason, next, action: ACTION_OF[c] ?? null, details: c === FALLBACK_CODE ? failureDetail(failure, true) : '' }
}
