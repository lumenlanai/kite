import { t } from '../i18n'
import { effortLevelName, modelDisplayName } from './modelLabel'

/** Only creation selectors mark defaults. Empty still submits no override to the CLI. */
export function creationModelDefault(value: string | null | undefined, labels?: Readonly<Record<string, string>> | null): string {
  if (['default', 'auto', 'inherit', 'opus', 'sonnet', 'haiku', 'fable', 'opusplan'].includes((value ?? '').trim().toLowerCase().replace(/\[1m\]$/, ''))) return t('runOptions.inherit')
  return value?.trim() ? t('runOptions.defaultChoice', { value: modelDisplayName(value, labels) }) : t('runOptions.inherit')
}

export function creationEffortDefault(value: string | null | undefined): string {
  if (['default', 'auto', 'inherit'].includes((value ?? '').trim().toLowerCase())) return t('runOptions.inherit')
  const label = effortLevelName(value)
  return label ? t('runOptions.defaultChoice', { value: label }) : t('runOptions.inherit')
}

/**
 * 服务端按「这台电脑 × 这个智能体」的清单拒绝某一项时回的码，对应到被拒的是模型还是思考深度。
 * 用户没主动选的那一项不该卡住启动：前端把它丢回「默认」并如实说一句；服务端的严格校验不动。
 */
export type RejectedRunOption = 'model' | 'effort'

export function rejectedRunOption(code: string | undefined): RejectedRunOption | null {
  if (code === 'effort_unsupported' || code === 'effort_requires_model') return 'effort'
  if (code === 'invalid_model' || code === 'model_unsupported' || code === 'model_upgrade_required') return 'model'
  return null
}
