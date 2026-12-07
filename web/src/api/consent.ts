// 告知同意 REST 客户端。鉴权：携 account access JWT（Authorization: Bearer），
// 与 onboarding / notify / WS 同一身份；owner 守门在 relay（按已验签 actor 读写自己的同意记录）。
//
// 契约（relay，web 组 cors+webAuth）：
//   GET  /v1/consents → 200 { "privacy":"v1", "terms":"v1" }（actor 已同意各政策版本 map；无 → 空对象 {}）。
//   POST /v1/consents body { "kind":"privacy", "version":"v1" } → 204（无 body）；非法 kind/version → 400。
//                    kind 仅取 privacy | terms | voice。

import { config } from './config'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { accessToken } from '@lumenlanai/kite-web/auth'

export type ConsentKind = 'privacy' | 'terms' | 'voice'

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}` }
}

// getConsents 拉 actor 已同意的各政策版本 map。无记录 → relay 回空对象（不 404）。
export async function getConsents(): Promise<Record<string, string>> {
  const resp = await fetch(`${config.apiBase}/consents`, { headers: await authHeaders() })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.consent.load', { status: resp.status })))
  }
  const data = (await resp.json().catch(() => ({}))) as Record<string, string> | null
  return data ?? {}
}

// postConsent 提交一条同意（upsert）。relay 回 204（无 body）；非 2xx 抛错（红线 G1，调用方诚实提示）。
export async function postConsent(kind: ConsentKind, version: string): Promise<void> {
  const resp = await fetch(`${config.apiBase}/consents`, {
    method: 'POST',
    headers: { ...(await authHeaders()), 'Content-Type': 'application/json' },
    body: JSON.stringify({ kind, version }),
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.consent.submit', { status: resp.status })))
  }
}
