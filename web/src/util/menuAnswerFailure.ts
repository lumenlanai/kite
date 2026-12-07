import { interpolate, locale } from '../i18n'
import { chatMessages, type ChatMessageKey } from '../i18n/chat'
import { uiModeMessages } from '../i18n/uiMode'

// 点选 / 应答没成功时给用户看的话。relay 与 daemon 只回原因码，文案在这里查；认不出的码走兜底，
// 任何位置都不得露出原因码原文。
const KEY_OF: Record<string, ChatMessageKey> = {
  menu_changed: 'waitFailGeneric',
  option_out_of_range: 'waitFailGeneric',
  answers_mismatch: 'waitFailGeneric',
  stopped: 'waitFailStopped',
  text_required: 'waitFailTextRequired',
  text_rejected: 'waitFailTextRejected',
  picks_invalid: 'waitFailPicks',
  submit_not_reached: 'waitFailSubmit',
  unsupported: 'waitFailTerminal',
  write_failed: 'waitFailSent',
  session_gone: 'waitFailGone',
  session_ended: 'waitFailGone',
  answer_taken: 'waitFailTaken',
  text_unsupported: 'waitFailTextUnsupported',
  not_found: 'waitFailGone',
  busy: 'waitFailBusy',
  machine_offline: 'waitFailOffline',
  execution_denied: 'waitFailDenied',
  not_allowed: 'waitFailDenied',
  observe_only: 'waitFailWatchOnly',
  no_reply: 'waitFailNoReply',
  offline: 'waitFailNetwork',
  input_draft: 'waitFailInputDraft',
}

export function menuAnswerFailureMessage(reason?: string): string {
  const words = chatMessages[locale.value] as Record<string, string>
  return interpolate(words[KEY_OF[reason ?? ''] ?? 'waitFailGeneric'] ?? '', { mode: uiModeMessages[locale.value].geekName })
}
