// 头像自己保证各家标识的登记表已加载：群页可能是用户打开的第一页，不能指望会话列表等别的组件先拉过。
// 登记表来自 /agents/supported（按 vendor 给 icon），没有标识的 vendor 回落到通用图标；整页只拉一次，失败后下次渲染再试。
import { config } from '../../api/config'
import { fetchSupportedAgents } from '../../api/supportedAgents'
import { setAgentLooks } from '../../util/agentDisplay'

let requested = false

export function ensureAgentLooks(): void {
  if (requested) return
  requested = true
  if (import.meta.env.DEV && config.mock) {
    void import('../../api/mockAgentLooks').then((m) => m.seedAgentMarkLooks())
    return
  }
  void fetchSupportedAgents().then(setAgentLooks).catch(() => { requested = false })
}
