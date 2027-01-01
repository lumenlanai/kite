import { expect, it } from 'vitest'
import { approvalFactLines } from './approvalCard'

it('审批方式的前后取值都说成人话', () => {
  expect(approvalFactLines([{ code: 'defaultMode', params: { from: 'ask', to: 'auto' } }])[0]!.text).toBe('新会话的审批方式：逐个问你 → 不逐个问')
})
