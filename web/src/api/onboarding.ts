// 首登激活引导 REST 客户端。鉴权：携 account access JWT（Authorization: Bearer），
// 与 notify / machine / WS 同一身份；owner 守门在 relay（按已验签 actor 读写自己一行，跨设备一致）。
//
// 服务端权威：进度存 relay（GET/PUT /v1/onboarding），localStorage 仅 first-paint 加速缓存（见 stores/onboarding.ts）。
// checklist 是不透明对象（web 拥有键语义，relay 原样存取）。

import { config } from './config'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { accessToken } from '@lumenlanai/kite-web/auth'

// OnboardingChecklist 五项激活判据 + 内部记账键（relay 不解析，原样存取）。
export interface OnboardingChecklist {
  machineConnected?: boolean // ① 接入第一台机器（fleet ≥1 online）
  sessionOpened?: boolean // ② 打开第一个会话（attach）
  sawTui?: boolean // ③ 网页发指令看真 TUI 镜像（收首批 PTY 输出）
  secondMachine?: boolean // ④ 接第二台机 / 第二个 agent（加分项、非必达）
  [key: string]: boolean | number | undefined
  // ── 内部记账（48h 多机干预；不在 checklist 五项展示）──
  firstMachineAt?: number // 首台机器连入时刻（ms）；驱动「超时未接第 2 台」一次性引导卡
  multiNudgeDismissed?: boolean // 多机引导卡已被关过（只弹一次）
}

export interface OnboardingState {
  completed: boolean
  dismissed: boolean
  tourSeen: boolean
  checklist: OnboardingChecklist
}

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}` }
}

// fetchOnboarding 拉服务端权威状态。无行 → relay 回默认空态（不 404）。
export async function fetchOnboarding(): Promise<OnboardingState> {
  const resp = await fetch(`${config.apiBase}/onboarding`, { headers: await authHeaders() })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.onboarding.load', { status: resp.status })))
  }
  const data = (await resp.json()) as Partial<OnboardingState>
  return normalize(data)
}

// putOnboarding 整体覆盖式写入服务端。
export async function putOnboarding(state: OnboardingState): Promise<OnboardingState> {
  const resp = await fetch(`${config.apiBase}/onboarding`, {
    method: 'PUT',
    headers: { ...(await authHeaders()), 'Content-Type': 'application/json' },
    body: JSON.stringify(state),
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.onboarding.save', { status: resp.status })))
  }
  const data = (await resp.json()) as Partial<OnboardingState>
  return normalize(data)
}

// normalize 把后端回包补齐为完整 OnboardingState（缺字段回落 false / 空对象）。
export function normalize(data: Partial<OnboardingState> | null | undefined): OnboardingState {
  return {
    completed: !!data?.completed,
    dismissed: !!data?.dismissed,
    tourSeen: !!data?.tourSeen,
    checklist: { ...(data?.checklist ?? {}) },
  }
}
