// 智能体标识的预览场景（也是 CI 门的参照场景）：vendor 用登记表里的真实值，图标由示例登记提供。
import AgentMark from '../../components/agentloop/AgentMark.vue'
import { seedAgentMarkLooks } from '../../api/mockAgentLooks'
import type { Scene } from '../main'
import type { Session } from '../../wire/view'

const session = (id: string, vendor: string) => ({ id, vendor, agent: vendor, machineId: 'PC-A', running: true }) as unknown as Session

const scene: Scene = {
  component: AgentMark,
  cases: {
    'claude-working': { props: { session: session('s1', 'claude-code'), status: 'working' }, seed: seedAgentMarkLooks },
    'claude-idle': { props: { session: session('s2', 'claude-code'), status: 'roundDone' }, seed: seedAgentMarkLooks },
    'codex-working': { props: { session: session('s3', 'codex'), status: 'working' }, seed: seedAgentMarkLooks },
    'deepseek-working': { props: { session: session('s4', 'deepseek-harness'), status: 'working' }, seed: seedAgentMarkLooks },
    'unknown-vendor': { props: { session: session('s5', 'no-such-vendor'), status: 'working' }, seed: seedAgentMarkLooks },
  },
}
export default scene
