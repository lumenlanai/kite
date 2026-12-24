// 账号的「使用方式」偏好（极客模式 / 对话模式）与界面语言。服务端权威、账号级：换设备、换浏览器看到同一个选择。
// 智能体也能替用户切换（setBy='agent'），界面据此提示「由智能体设置」。
// relay 只回码不回文案：错误按码查文案，认不出的落到兜底句。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { mockUiPrefs } from './uiPrefsMock'
import type { AppNavPrefs } from '../wire/apps'

export type UiMode = 'geek' | 'easy'
export type UiLocale = 'zh' | 'en'
/** 默认模式：打开云鸢时进入控制台（developer）还是创作台（creator）。 */
export type Focus = 'developer' | 'creator'
export type CreateOwnAsk = 'yes' | 'later'

/** uiMode=null 表示这个账号还没选过；revision=0 表示从没写过。 */
export interface UiPrefsView {
  uiMode: UiMode | null
  /** 账号的界面语言，也决定新开对话里智能体写给用户的语言；null = 还没选过。旧版服务端不带这个字段（undefined）。 */
  locale?: UiLocale | null
  /** 默认模式；null = 还没选过（老账号读作 developer，不写库）。旧版服务端不带这个字段（undefined）。 */
  focus?: Focus | null
  /** 画画、做网页默认在哪儿做：'cloud' 或一台电脑的 machineId；null = 没选过。旧版服务端不带这个字段（undefined）。 */
  createRunOn?: string | null
  /** 第一张画完后「你有自己的电脑吗？」那句轻问的答案；null = 还没答过。 */
  createOwnAsk?: CreateOwnAsk | null
  /** 顶栏应用偏好；旧版服务端不带这个字段（undefined），未设置时服务端输出 null。 */
  appNav?: AppNavPrefs | null
  revision: number
  setBy: 'user' | 'agent' | ''
  updatedAt?: string
}

export interface UiPrefsChange {
  /** uiMode、locale、focus、createRunOn、createOwnAsk、appNav 至少带一个；没带的保持不变。 */
  uiMode?: UiMode
  locale?: UiLocale
  focus?: Focus
  createRunOn?: string
  createOwnAsk?: CreateOwnAsk
  appNav?: AppNavPrefs
  expectedRevision: number
  /** 同一次选择的重试必须带同一个键：服务端据此只写一次。 */
  idempotencyKey: string
}

/** 读到之后别处改过（ui_prefs_conflict）时 current 带着服务端当前值。 */
export class UiPrefsApiError extends Error {
  constructor(
    readonly code: string,
    readonly status: number,
    readonly current?: UiPrefsView,
  ) {
    super(code)
  }
}

async function request(method: 'GET' | 'PUT', body?: UiPrefsChange): Promise<UiPrefsView> {
  if (import.meta.env.DEV && config.mock) return mockUiPrefs.request(method, body)
  const token = await accessToken()
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}/me/ui-prefs`, {
      method,
      cache: 'no-store',
      headers: { Authorization: `Bearer ${token}`, ...(body ? { 'Content-Type': 'application/json' } : {}) },
      ...(body ? { body: JSON.stringify(body) } : {}),
    })
  } catch {
    throw new UiPrefsApiError('network', 0)
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as { error?: unknown; current?: UiPrefsView }
    throw new UiPrefsApiError(typeof data.error === 'string' ? data.error : `http_${resp.status}`, resp.status, data.current)
  }
  return (await resp.json()) as UiPrefsView
}

export function getUiPrefs(): Promise<UiPrefsView> {
  return request('GET')
}

/** 选 / 改使用方式或语言；读到之后别处改过回 ui_prefs_conflict（不覆盖，current 是最新值）。 */
export function setUiPrefs(change: UiPrefsChange): Promise<UiPrefsView> {
  return request('PUT', change)
}
