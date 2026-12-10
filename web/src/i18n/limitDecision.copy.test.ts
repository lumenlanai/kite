import { afterEach, describe, expect, it } from 'vitest'
import { setLocale, t } from './index'
import { secretModeFailText } from '../util/limitDecision'

afterEach(() => setLocale('zh'))

describe('permission switch copy', () => {
  it('describes resuming in the requested mode and returning to the previous mode', () => {
    setLocale('zh')
    expect(t('sm.interrupt')).toContain('接不上会回到原来的模式')
    setLocale('en')
    expect(t('sm.interrupt')).toContain('goes back to its previous mode')
  })

  it('renders known failures and keeps unknown codes out of the copy', () => {
    for (const lang of ['zh', 'en'] as const) {
      setLocale(lang)
      const generic = secretModeFailText('unrecognized_switch_failure', 'claude')
      expect(generic).toContain(t('sm.fail.generic'))
      expect(generic).not.toContain('unrecognized_switch_failure')
      expect(secretModeFailText('resume_unavailable', 'claude')).toContain(t('sm.fail.resume_unavailable'))
      expect(secretModeFailText('switch_timeout', 'claude')).toContain(t('sm.fail.switch_timeout'))
    }
  })
})
