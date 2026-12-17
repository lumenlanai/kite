// 智能体标识的预览场景（也是 CI 门的参照场景）：vendor 用登记表里的真实值，图标由示例登记提供。
import AgentMark from '../../components/agentloop/AgentMark.vue'
import { agentMarkLooks, seedAgentMarkLooks } from '../../api/mockAgentLooks'
import type { Scene } from '../main'
import type { Session } from '../../wire/view'
import type { AgentMotion } from '../../api/supportedAgents'

const session = (id: string, vendor: string) => ({ id, vendor, agent: vendor, machineId: 'PC-A', running: true }) as unknown as Session
// 每种动效取登记表里第一个带图标的智能体，场景跟着登记走，不在这里写名字。
const registered = (motion: AgentMotion) => agentMarkLooks.find((look) => look.icon && look.motion === motion)?.vendor ?? ''
const bloom = registered('bloom')
const spin = registered('spin')
const sway = registered('sway')

const scene: Scene = {
  component: AgentMark,
  cases: {
    'claude-working': { props: { session: session('s1', bloom), status: 'working' }, seed: seedAgentMarkLooks },
    'claude-idle': { props: { session: session('s2', bloom), status: 'roundDone' }, seed: seedAgentMarkLooks },
    'codex-working': { props: { session: session('s3', spin), status: 'working' }, seed: seedAgentMarkLooks },
    'deepseek-working': { props: { session: session('s4', sway), status: 'working' }, seed: seedAgentMarkLooks },
    'unknown-vendor': { props: { session: session('s5', 'no-such-vendor'), status: 'working' }, seed: seedAgentMarkLooks },
  },
}
export default scene
