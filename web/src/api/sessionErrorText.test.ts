import { startFailureText } from '../util/actionStartFailure'
import { afterEach, describe, expect, it } from 'vitest'
import { locale, t } from '../i18n'
import { sessionErrorText } from './errors'

afterEach(() => { locale.value = 'zh' })

describe('permission startup errors', () => {
  it.each(['zh', 'en'] as const)('renders agent failures safely in %s', (language) => {
    locale.value = language
    for (const code of ['agent_rate_limited', 'agent_quota_exhausted', 'dsh_agent_error', 'dsh_prompt_key_missing']) {
      const text = sessionErrorText({ code, message: 'private request', stderrTail: 'secret-tail' })
      expect(text).not.toMatch(/private request|secret-tail|agent_rate_limited|agent_quota_exhausted/)
      if (language === 'en') expect(text).not.toMatch(/[一-龥]/)
    }
  })
  // 起会话被拒的几个审批码：文案逐字固定，不带命令行参数、不露码、不露服务端原句，英文界面不混中文。
  it.each(['zh', 'en'] as const)('renders the approval-mode refusals in %s without CLI diagnostics', (language) => {
    locale.value = language
    const expected: Record<string, [string, string]> = {
      permission_mode_disabled: ['这台电脑关掉了审批设置，所选的审批方式用不了。请在电脑设置里改成「默认」后再试。', "Approval settings are turned off on this computer, so the selected approval mode can't be used. Switch it to Default in the computer's settings and try again."],
      permission_mode_invalid: ['这个智能体没有所选的审批方式。请刷新电脑设置后重试。', "This agent doesn't have the selected approval mode. Refresh the computer's settings and try again."],
      permission_mode_not_allowed: ['这台电脑不允许用这种审批方式。请改选「默认」再试。', "This computer doesn't allow that approval mode. Choose Default and try again."],
      permission_mode_unsupported: ['这个智能体用不了所选的审批方式。', "This agent can't use the selected approval mode."],
      permission_mode_cli_unsupported: ['这台电脑上的智能体版本用不了所选的审批方式，请更新后再试。', "The agent version on this computer can't use the selected approval mode. Update it and try again."],
      permission_mode_transport_unsupported: ['这种对话方式用不了所选的审批方式。', "This kind of conversation can't use the selected approval mode."],
    }
    for (const [code, [zh, en]] of Object.entries(expected)) {
      const text = sessionErrorText({ code, message: 'codex -a untrusted approval_policy unsupported', stderrTail: '/private/config.toml internal-marker' })
      expect(text, code).toBe(language === 'zh' ? zh : en)
      expect(text, code).not.toMatch(/untrusted|approval_policy|config.toml|internal-marker|permission_mode/)
    }
  })
  // 设备用途闸：relay 只回码，话由网页按当前语言说；英文界面不得出现服务端的中文原句，也不露码。
  it.each(['zh', 'en'] as const)('renders the computer-purpose refusals in %s', (language) => {
    locale.value = language
    for (const code of ['machine_kind_not_dispatchable', 'machine_kind_unavailable']) {
      const text = sessionErrorText({ code, message: '「PC」被标为环境机，不用来开新会话或派活。', stderrTail: '' })
      expect(text).not.toContain(code)
      expect(text).not.toContain('PC')
      if (language === 'en') expect(text).not.toMatch(/[一-龥]/)
    }
    expect(sessionErrorText({ code: 'machine_kind_not_dispatchable' })).toContain(language === 'zh' ? '「设备」页' : 'Devices page')
  })
  // OpenCode 接入的三类失败：daemon 只回码，话按当前语言说；英文界面不混中文，两种语言都不露码与内部词。
  it.each(['zh', 'en'] as const)('renders the OpenCode refusals in %s without leaking codes', (language) => {
    locale.value = language
    for (const code of ['agent_probe_undetermined', 'agent_terminal_only', 'tools_not_attached']) {
      const text = sessionErrorText({ code, message: '服务端原句（不应出现）', stderrTail: 'secret-tail' })
      expect(text).not.toContain(code)
      expect(text).not.toContain('服务端原句')
      expect(text).not.toContain('secret-tail')
      expect(text).not.toMatch(/standalone|MCP|plugin|插件|serve\b|session\./i)
      expect(text.trim().length).toBeGreaterThan(10)
      if (language === 'en') expect(text).not.toMatch(/[一-龥]/)
    }
    expect(sessionErrorText({ code: 'agent_terminal_only' })).toContain(language === 'zh' ? '终端会话' : 'terminal sessions')
  })
  // 会话中途 / 起会话的六类失败：relay、daemon 只回码，网页按码出话。每个码都要有自己的一句，
  // 不能落到「启动失败」的兜底、不能透出服务端原句或码，英文界面不混中文。
  it.each(['zh', 'en'] as const)('renders the turn and start refusals in %s by code', (language) => {
    locale.value = language
    const codes = ['turn_in_progress', 'turn_mark_unavailable', 'input_encode_failed', 'model_unsupported', 'effort_unsupported', 'turn_start_failed']
    const fallback = t('err.session.startFailed')
    const seen = new Set<string>()
    for (const code of codes) {
      const text = sessionErrorText({ code, message: '服务端原句 claude -m opus（不应出现）', stderrTail: 'secret-tail' })
      expect(text, code).not.toBe(fallback)
      expect(text, code).not.toContain(code)
      expect(text, code).not.toMatch(/服务端原句|claude|secret-tail|--model/)
      expect(text.trim().length, code).toBeGreaterThan(8)
      if (language === 'en') expect(text, code).not.toMatch(/[一-龥]/)
      seen.add(text)
    }
    // 六个码六句话，不共用一句。
    expect(seen.size).toBe(codes.length)
  })
  it('preserves unrelated session errors', () => {
    expect(sessionErrorText({ message: 'The file is missing', stderrTail: 'details' }))
      .toBe('The file is missing\ndetails')
  })
})

 it.each(['zh', 'en'] as const)('fits the START sentence in %s', (language) => {
   locale.value = language
   const reason = t('actionCodename.startFailure.reason.permission_mode_cli_unsupported')
   const text = startFailureText({machine: 'Laptop',code:'permission_mode_cli_unsupported'})
   expect(text).not.toContain('。请')
   expect(reason).not.toMatch(/请|[.!。]$/)
   expect(reason).not.toMatch(/^The /)
   expect(text).toContain('Laptop')
 })
