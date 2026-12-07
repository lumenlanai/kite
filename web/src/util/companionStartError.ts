// 陪同行动起不来时，把服务端回的码说成用户听得懂的话。新建行动页与新建会话弹框共用这一份，
// 码只在这里翻译：认不出的码落到笼统的一句，不把码本身露出来。
import { locale, t } from '../i18n'
import { actionGrantMessages } from '../i18n/actionGrant'
import { TaskApiError } from '../api/tasks'
import { actionErrorText } from './actionCodenameError'

export function companionStartErrorText(error: unknown, ctx: { agent: string; codename: string }): string {
  if (!(error instanceof TaskApiError)) return t('workflow.composer.companionFailed')
  switch (error.code) {
    case 'codename_taken':
      return t('actionCodename.compose.taken', { name: ctx.codename.trim() })
    case 'codename_invalid':
      return t('actionCodename.compose.invalid')
    case 'effort_unsupported':
      return t('workflow.composer.effortUnsupported', { agent: ctx.agent })
    case 'effort_requires_model':
      return t('workflow.composer.effortRequiresModel')
    case 'invalid_model':
    case 'model_unsupported':
      return t('workflow.composer.modelInvalid', { agent: ctx.agent })
    case 'model_upgrade_required':
      return t('workflow.composer.modelUpgradeRequired')
    case 'session_start_rate_limited':
      return t('workflow.composer.startRateLimited')
    case 'human_identity_required':
      return t('tasks.err.humanRequired')
    case 'no_online_machine':
      return actionGrantMessages[locale.value].createNoOnlineMachine
    case 'demo_denied':
      return t('actionCodename.error.demo_denied')
    case 'machine_kind_not_dispatchable':
    case 'machine_kind_unavailable':
      return actionErrorText(error)
    default:
      return t('workflow.composer.companionFailed')
  }
}
