import AgentMark from '../../src/components/agentloop/AgentMark.vue'
const s = (vendor: string) => ({ id: 's-' + vendor, vendor })
export default {
  component: AgentMark,
  cases: {
    'claude 工作中': { session: s('claude'), status: 'working' },
    'claude 空闲': { session: s('claude'), status: 'idle' },
    'codex 工作中': { session: s('codex'), status: 'working' },
  },
}
