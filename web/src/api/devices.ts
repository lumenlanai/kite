import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t } from '../i18n'

export interface DeviceUsage { upBytes: number; downBytes: number; audioUpBytes: number; hostBytes: number; turns: number; audioMs: number; countsTowardAllowance: false }
export interface DesktopDevice {
 deviceId: string; name: string; model: string; fwVersion: string; online: boolean
 lastSeenAt?: number; attentionCount: number; battery?: { pct?: number; charging?: boolean; present?: boolean }
 voiceHost?: string; voiceHostName?: string; voiceAvailable: boolean; mute: boolean
 approveOnDevice: boolean; timezone?: string
 // 喇叭音量与可调范围（relay 回 volumeMin / volumeMax）；没调过时是默认值。
 volume?: number; volumeMin?: number; volumeMax?: number
  usage?: DeviceUsage; usageUnavailable?: boolean
 // 设备类型代码（relay 只回码）：lanlan_desk = 桌面语音助手设备；信号只给强弱三档，不给数字；
 // 离线时的最后一次电量（at 为 Unix 秒）由 relay 落库，在线时看 battery。
 kind?: string; signal?: 'strong' | 'medium' | 'weak'; lastBattery?: { pct?: number; charging?: boolean; at?: number }
 // 语音对话额度现在能不能用；账号没切到平台回答时不出现。
 answerReady?: 'ready' | 'needs_allowance' | 'unavailable' | 'unknown'
}
export interface VoiceHost { host: string; name: string }
export interface DeviceList { devices: DesktopDevice[]; voiceHosts?: VoiceHost[]; platformAnswer?: boolean }
class DeviceError extends Error { constructor(public code: string) { super(code) } }
export function deviceErrorText(error: unknown): string {
 const code = error instanceof DeviceError ? error.code : ''
 if (code === 'gone' || code === 'code_expired' || code === 'pair_invalid') return t('devices.expired')
 if (code === 'rate_limited') return t('devices.limited')
 if (code === 'not_allowed' || code === 'forbidden') return t('devices.denied')
 if (code === 'invalid_request') return t('devices.invalid')
 return t('devices.error')
}
// mock 模式的默认设备：一台在线、一台离线，覆盖电量 / 信号 / 最后一次电量等状态（验收现场可用 sessionStorage 覆盖）。
// i18n-allow-block: 只在 mock 分支使用的示例设备，生产构建会摇掉
const MOCK_DEVICES: DeviceList = {
 devices: [
  { deviceId: 'mock_a', name: '书桌澜澜', model: 'desk', kind: 'lanlan_desk', fwVersion: '0.2.3', online: true, attentionCount: 2, voiceAvailable: true, mute: false, approveOnDevice: true, volume: 80, volumeMin: 20, volumeMax: 100, signal: 'strong', battery: { pct: 85, charging: true }, answerReady: 'ready', usage: { upBytes: 1200000, downBytes: 800000, audioUpBytes: 100000, hostBytes: 0, turns: 12, audioMs: 4000, countsTowardAllowance: false } },
  { deviceId: 'mock_b', name: '卧室澜澜', model: 'desk', kind: 'lanlan_desk', fwVersion: '0.2.2', online: false, attentionCount: 0, voiceAvailable: false, mute: true, approveOnDevice: false, volume: 45, volumeMin: 20, volumeMax: 100, lastSeenAt: Math.floor(Date.now() / 1000) - 3 * 3600, lastBattery: { pct: 42, charging: false, at: Math.floor(Date.now() / 1000) - 3 * 3600 }, usage: { upBytes: 0, downBytes: 0, audioUpBytes: 0, hostBytes: 0, turns: 0, audioMs: 0, countsTowardAllowance: false } },
 ],
 voiceHosts: [], platformAnswer: true,
}
// i18n-allow-block-end
export async function devicesAPI<T>(path = '', method = 'GET', body?: unknown): Promise<T> {
 if (config.mock && method === 'GET') {
  const seeded = sessionStorage.getItem('kite.validation.devices')
  const data: DeviceList = seeded ? JSON.parse(seeded) : config.mockFleet === 'empty' ? { devices: [], voiceHosts: [], platformAnswer: true } : MOCK_DEVICES
  if (!path) return data as T
  if (path.startsWith('/usage')) return { upBytes: 0, downBytes: 0, audioUpBytes: 0, hostBytes: 0, turns: 0, audioMs: 0, countsTowardAllowance: false } as T
 }
 const token = await accessToken()
 const response = await fetch(`${config.apiBase}/devices${path}`, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body), cache: 'no-store' })
 const data = await response.json().catch(() => ({}))
 if (!response.ok) throw new DeviceError(data.code || data.error || 'unavailable')
 return data as T
}
export function deviceBytes(usage: DeviceUsage): number { return usage.upBytes + usage.downBytes + usage.hostBytes }
