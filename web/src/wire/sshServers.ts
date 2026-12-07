export const SSH_SERVERS_PATH = '/v1/ssh-servers'

export interface SSHServerScope {
  kind: 'personal' | 'team' | 'org'
  teamId?: string
  label: string
}

export interface SSHServerAccess {
  manage: boolean
  terminal: boolean
  delegate: boolean
}

export interface SSHCredentialView {
  method: 'password' | 'key'
  rev: number
  updatedAt: number
}

export interface SSHHostKeyView {
  state: 'unverified' | 'trusted'
  algorithm?: string
  fingerprint?: string
  pendingAlgorithm?: string
  pendingFingerprint?: string
}

export interface SSHServerView {
  serverId: string
  name: string
  host: string
  port: number
  username: string
  authMethod: 'password' | 'key'
  scope: SSHServerScope
  state: 'active' | 'disabled' | 'deleted'
  credential: SSHCredentialView | null
  hostKey: SSHHostKeyView
  access: SSHServerAccess
  version: number
  updatedAt: number
}

export interface SSHServerList {
  servers: SSHServerView[]
  next?: string
}

export interface SSHServerCreateRequest {
  idempotencyKey: string
  name: string
  host: string
  port: number
  username: string
  authMethod: 'password' | 'key'
  scope: Omit<SSHServerScope, 'label'>
  hostKeyFingerprint?: string
}

export interface SSHServerUpdateRequest {
  expectedVersion: number
  name?: string
  host?: string
  port?: number
  username?: string
}

export interface SSHServerCredentialRequest {
  expectedVersion: number
  authMethod: 'password' | 'key'
  password?: string
  privateKey?: string
  passphrase?: string
}

export interface SSHServerCredentialResponse {
  credential: SSHCredentialView
}

export interface SSHServerHostKeyRequest {
  expectedVersion: number
  algorithm: string
  fingerprint: string
}

export interface SSHServerStateRequest {
  expectedVersion: number
  state: 'active' | 'disabled'
}

export interface SSHServerUsageRecord {
  sessionId: string
  startedBy: string
  operator: string
  via: 'terminal' | 'delegate'
  startedAt: number
  endedAt: number | null
  endCode: string
}

export interface SSHServerUsagePage {
  records: SSHServerUsageRecord[]
  next?: string
}

export interface SSHServerGrant {
  teamId: string
  memberId: string
  terminal: boolean
  delegate: boolean
}

export interface SSHServerGrantsRequest {
  expectedVersion: number
  grants: SSHServerGrant[]
}

export interface SSHServerGrantsResponse {
  grants: SSHServerGrant[]
  version: number
  next?: string
}
