import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { humanizeError } from './errors'
import { t } from '../i18n'
import type { AgentInfo } from '../wire/view'

export interface ActionDevice {
  id: string
  displayName?: string
  hostname?: string
  os?: string
  online: boolean
  connectedAt?: string
  offlineSince?: string
  lastSeen?: string
  daemonVersion?: string
  daemonStartedAt?: string
  agents: AgentInfo[]
  sessions: Array<{ id: string; title: string; agent: string; role: string }>
}
export async function listActionDevices(actionId: string): Promise<{ actionId: string; devices: ActionDevice[] }> {
  if (import.meta.env.DEV && config.mock && config.restartMock !== 'off') return (await import('./restartMock')).mockListActionDevices(actionId)
  const token = await accessToken()
  const response = await fetch(`${config.apiBase}/actions/${encodeURIComponent(actionId)}/devices`, {
    headers: { Authorization: `Bearer ${token}` },
  })
  if (!response.ok) throw new Error(humanizeError(await response.text(), t('fleet.devices.loadFailed')))
  return response.json()
}
