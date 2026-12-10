import { expect, it } from 'vitest'
import { sessionTreeLabel } from './format'

// 标题里冗余的「<智能体> · 」前缀只按这条会话自己的智能体名（和 shell）去，不认任何名单；用户自己写的标题不误削。
it('C19 会话标题前缀：只去自己的智能体名与 shell', () => {
  const label = (agent: string, title: string) => sessionTreeLabel({ id: 's1', agent, title })
  expect(label('zz-agent', 'zz-agent · myproject')).toBe('myproject')
  expect(label('zz-agent', 'shell · myproject')).toBe('myproject')
  expect(label('zz-agent', 'claude · myproject')).toBe('claude · myproject')
  expect(label('zz-agent', 'Plan · Step 2')).toBe('Plan · Step 2')
  expect(label('zz-agent', 'zz-agent · ')).toBe('zz-agent ·')
})
