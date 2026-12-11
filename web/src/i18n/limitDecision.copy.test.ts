import { afterEach, describe, expect, it } from 'vitest'
import { setLocale, t } from './index'
import { secretModeFailText } from '../util/limitDecision'

afterEach(() => setLocale('zh'))

describe('permission switch copy', () => {
  it('describes stopping and resuming in the requested mode', () => {
    setLocale('zh')
    expect(t('sm.interrupt')).toContain('再用新模式接着刚才的内容继续')
    setLocale('en')
    expect(t('sm.interrupt')).toContain('picks up where it left off in the new mode')
  })

  it('renders known failures and keeps unknown codes out of the copy', () => {
    for (const lang of ['zh', 'en'] as const) {
      setLocale(lang)
      const generic = secretModeFailText('unrecognized_switch_failure', 'claude')
      expect(generic).toContain(t('sm.fail.generic'))
      expect(generic).not.toContain('unrecognized_switch_failure')
      expect(secretModeFailText('resume_unsupported', 'claude')).toContain(t('sm.fail.resume_unsupported'))
      expect(secretModeFailText('switch_timeout', 'claude')).toContain(t('sm.fail.switch_timeout'))
    }
  })
})
