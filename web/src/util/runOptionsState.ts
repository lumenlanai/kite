import type { ModelOption } from '../api/modelOptions'
import { interpolate, locale, t } from '../i18n'
import { chatSwitchMessages } from '../i18n/chatSwitch'
import { modelReadNoticeKey } from '../api/modelOptions'
import { agentDisplayOf } from './agentDisplay'

export type RunOptionsState = 'loading' | 'updating' | 'ready' | 'failed' | 'none'
export function runOptionsState(state: 'idle' | 'loading' | 'ready' | 'error', row: ModelOption | null, refreshing = false, error?: string): RunOptionsState {
  const hasModels = !!row?.models.length
  if (refreshing || row?.readState === 'reading') return hasModels ? 'updating' : 'loading'
  if (error) return 'failed'
  if (!row) return state === 'error' ? 'failed' : state === 'idle' || state === 'loading' ? 'loading' : 'none'
  if (row.readState === 'failed') return 'failed'
  if (row.readState === 'ok') return 'ready'
  return 'none'
}
export function runOptionsFailText(reason?: string, agent = ''): string {
  const words = chatSwitchMessages[locale.value]
  if (!reason) return words.optionsFailed
  if (reason === 'catalog_stale') return interpolate(words.optionsCatalogStale, { agent: agentDisplayOf(agent) ?? agent })
  return t(modelReadNoticeKey(reason), { agent })
}
