import { afterEach, expect, it } from 'vitest'
import { resetAgentDisplays, setAgentDisplays } from '../../util/agentDisplay'
import { containerAgentOptions } from './containerAgentMatrix'

afterEach(() => resetAgentDisplays())

// 新建容器的智能体卡：谁有卡、叫什么、有没有「账号随文件保存」那句，都只看后台下发的能力位，不认名字。
it('C19 容器卡：只给声明了会话智能体的画卡，名字取登记的显示名；账号保存那句只在能力位声明时出现', () => {
  setAgentDisplays([{ name: 'zz-session', vendor: 'zz-agent', display: 'Zz Harness' }])
  const caps = [{ agent: 'zz-agent', sessionAgent: 'zz-session', channels: ['platform'], hostedRun: true, persistsAgentAccounts: true }, { agent: 'no-session', channels: ['byok'], hostedRun: false }]
  const [card, ...rest] = containerAgentOptions({ agents: caps })
  expect(rest).toEqual([])
  expect(card!.name).toBe('Zz Harness')
  expect(card!.cta).toBe('选 Zz Harness')
  expect(card!.rows.find((r) => r.key === 'persist')!.note).toBe('你在 Zz Harness 里自己添加的其它账号，也会随文件一起保存。')
  const [plain] = containerAgentOptions({ agents: [{ ...caps[0]!, persistsAgentAccounts: undefined }] })
  expect(plain!.rows.find((r) => r.key === 'persist')!.note).toBeUndefined()
})
