import { expect, it } from 'vitest'
import { defineComponent, h } from 'vue'
import { useFocusStore } from '../stores/focus'
import { openUiModeGate, puts } from './uiModeGate.fixture'

it('老账号（有使用方式、没有默认模式）不见、不写库', async () => {
  const focusGate = defineComponent(() => () => h('div', { 'data-testid': 'focus-gate' }))
  const { wrapper } = await openUiModeGate({ uiMode: 'geek' }, focusGate)
  expect(puts).toHaveLength(0)
  expect(useFocusStore().effective).toBe('developer')
  expect(wrapper.find('[data-testid="focus-gate"]').exists()).toBe(false)
  expect(wrapper.find('[data-testid="ui-mode-gate"]').exists()).toBe(false)
})
