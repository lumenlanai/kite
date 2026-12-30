export interface UnpricedModel {
  model?: string
  modelLabel?: string
}

export interface ActionSummary {
  actionId: string
  codename: string
  title: string
  state: string
  kind: string
  createdAt: string
  endedAt?: string
  hasRetroDoc: boolean
  memberCount: number
  reworkCount: number
}

export interface ActionListPage {
  actions?: ActionSummary[]
  nextAfter?: string
}

export interface RetroLane {
  laneKey: string
  reworkRounds?: number
  deliverables?: unknown[]
  reviews?: unknown[]
  reportPath?: string
  reportVersions?: number
}

export interface RetroCI {
  repo?: string
  scope?: string
  status?: string
  runs?: number | null
  failures?: number | null
}

export interface RetroFacts {
  actionId?: string
  codename?: string
  createdAt?: string
  endedAt?: string
  sessionCount?: number
  memberCount?: number
  laneCount?: number
  members?: unknown[]
  lanes?: RetroLane[]
  files?: unknown[]
  decisions?: unknown[]
  ci?: RetroCI[]
  rules?: unknown
  toolFailures?: { count?: number }[]
  toolFailuresStatus?: string
  costUsd?: number | null
  reportedCostUsd?: number
  estimatedCostUsd?: number
  priceEstimate?: { usd?: number; priced?: boolean; priceVersion?: string; unpriced?: UnpricedModel[] }
  unpricedModels?: UnpricedModel[]
  notes?: string[]
}

export interface DocSlice {
  path: string
  version: number
  text?: string
  offset?: number
  returned?: number
  totalRunes?: number
  truncated?: boolean
  nextOffset?: number
}

export interface ActionFolder {
  name: string
  path: string
  count?: number
  bytes?: number
}

export interface ActionFile {
  name: string
  path: string
  bytes?: number
  size?: number
  version: number
  updatedAt?: string
}

export interface ActionFilesPage {
  folders?: ActionFolder[]
  files?: ActionFile[]
  truncated?: boolean
  nextAfter?: string
}

export interface ActionLogItem {
  id: number
  kind: string
  body: string
  at: string
  writer?: string
}

export interface ActionLogPage {
  items?: ActionLogItem[]
  nextAfter?: number
  earlier?: boolean
}

export interface UsageAmount {
  costUsd?: number | null
  reportedCostUsd?: number | null
  estimatedCostUsd?: number | null
  estimateUsd?: number | null
  tokens?: { input?: number; output?: number; cacheRead?: number; cacheWrite?: number }
  reasoningTokens?: number
  calls?: number
  turns?: number
  conversations?: number
  unpricedModels?: UnpricedModel[]
  cliUsd?: number | null
}

export interface UsageRow extends UsageAmount {
  group: Record<string, string>
  model?: string
  modelLabel?: string
  providerLabel?: string
  priceTierLabel?: string
}

export interface UsageReport {
  from?: string
  to?: string
  groupBy?: string[]
  priceVersion?: string
  actions?: number
  total?: UsageAmount
  rows?: UsageRow[]
  nextCursor?: string
  prices?: unknown[]
  notes?: string[]
}
