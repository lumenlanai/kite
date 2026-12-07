import type { Session } from '../wire/view'

// 开发演示（mock）用：新建的会话和真实 relay 一样，自带一条轻量行动（没有代号、只有这一个会话）。
// action 是新口径；task 照旧给一份，让只认 task 的分组也能把它收进行动列表。
export function mockLightAction(sessionId: string, title: string): Pick<Session, 'action' | 'task'> {
  const id = `tk_mock_${sessionId.replace(/^s_/, '')}`
  return {
    action: { id, kind: 'light', role: 'main' },
    task: { id, title, role: 'main' },
  }
}
