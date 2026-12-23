import type { LocalText, OpsCredField } from './events'

// ── 保险箱（/v1/vault）：与 Go 一侧 wire/vault.go 逐字段对齐。任何一项都不带存着的值。────────

export interface VaultRef {
  id: string
  name: string
}

export interface VaultUse {
  installId?: string
  name: string
}

export interface VaultItem {
  id: string
  name: string
  kind: 'secret' | 'login' | 'plugin_secret' | 'agent_key'
  site: LocalText
  type: LocalText
  status: 'ok' | 'expiring' | 'expired' | 'rejected'
  expiresAt?: string
  usedBy: VaultUse[]
  fields?: OpsCredField[]
  actions: ('replace' | 'delete' | 'reconnect' | 'disconnect' | 'stop')[]
  checked?: boolean
  generation: number
}

export interface VaultType {
  key: string
  site: LocalText
  type: LocalText
  fields: OpsCredField[]
}

export interface VaultPage {
  items: VaultItem[]
  total: number
  needCount: number
  next?: string
  types: VaultType[]
}
