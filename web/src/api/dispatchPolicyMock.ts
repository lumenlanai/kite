// 派活分档的 mock（只在 dev 的 mock 分支被调用）：内存里一份，按机群快照里各智能体自报的清单算各台机器的可选项。
import type { DispatchPolicyDraft, DispatchPolicyState, MachineOptions, TierMissing, TierValues } from './dispatchPolicy'
import { config } from './config'
import { useFleetStore } from '../stores/fleet'

// i18n-allow-block: 示例账号的用户数据（档位名、用途、行动名），只在 dev 的 mock 分支存在
const SEED: DispatchPolicyDraft = {
  tiers: [
    { key: 'implement', label: '后台实现', description: '实现接口、修复缺陷与维护服务端代码', agent: 'codex', model: 'gpt-5.5', effort: 'medium' },
    { key: 'dt_mock_ui', label: '界面', description: '页面、交互与视觉打磨，需要截图核对', agent: 'claude', model: 'opus', effort: 'medium' },
    { key: 'review', label: '', description: '', agent: 'claude', model: 'opus', effort: 'high' },
    { key: 'dt_mock_sec', label: '安全评审', description: '权限、凭据与对外接口的安全把关', agent: '', model: '', effort: '' },
    { key: 'chore', label: '', description: '', agent: 'claude', model: 'haiku', effort: '' },
  ],
  defaultTier: 'implement',
}

// 示例里「还在用」的档：删它们会被拦下，列出占用方（视觉门用）。
const IN_USE: Record<string, { kind: string; id: string; name: string; tierKey: string; role?: string }[]> = {
  review: [
    { kind: 'action', id: 'tk_mock_1', name: '汇流', tierKey: 'review' },
    { kind: 'action_grant', id: 'g_mock', name: '', tierKey: 'review' },
  ],
}
// ?mockKey= 时多一档用 DeepSeek 的，用来看「不可用 N 台」悬浮里的真实原因。
const DEEPSEEK_TIER: TierValues = { key: 'dt_mock_ds', label: '低成本批量', description: '批量整理与低风险的重复活', agent: 'deepseek', model: '', effort: '' }
// i18n-allow-block-end

// 示例机群里没有自报清单的智能体：给 claude / codex 配一份像样的；有自报清单的（mockFeed 里的几台）按它们自己的来，自然就有「部分可用」。
const MOCK_MODELS: Record<string, string[]> = { claude: ['sonnet', 'opus', 'haiku'], codex: ['gpt-5.5'] }
const MOCK_EFFORTS: Record<string, string[]> = { claude: ['low', 'medium', 'high', 'xhigh'], codex: ['low', 'medium', 'high'] }

// 不带 ?mockTiers=1 时示例账号没有设置分档：与没有这个功能时一致。
let saved: DispatchPolicyDraft = config.mockTiers ? { ...SEED, tiers: config.mockKey ? [...SEED.tiers, DEEPSEEK_TIER] : SEED.tiers } : { tiers: [], defaultTier: '' }
let revision = config.mockTiers ? 1 : 0

function machineOptions(): MachineOptions[] {
  return useFleetStore().activeMachines.map((m) => ({
    machineId: m.id,
    machineName: m.displayName || m.hostname || m.id,
    online: m.online,
    agents: (m.supportedAgents ?? [])
      .filter((a) => a.installed)
      .map((a) => ({
        agent: a.name,
        models: a.models?.length ? [...a.models] : [...(MOCK_MODELS[a.name] ?? [])],
        efforts: a.efforts?.length ? [...a.efforts] : [...(MOCK_EFFORTS[a.name] ?? [])],
        // ?mockKey=：DeepSeek 的保存密钥当前用不了，原因随这一行给出。
        ...(config.mockKey && a.name === 'deepseek' ? { keyReason: config.mockKey === 'sync_pending' ? 'key_sync_pending' : 'key_not_allowed' } : {}),
      })),
  }))
}

function view(): DispatchPolicyState {
  const machines = machineOptions()
  return {
    revision,
    defaultTier: saved.defaultTier,
    tierKeys: [...new Set(['implement', 'design', 'review', 'chore', 'copy', ...saved.tiers.map(({ key }) => key)])].map((key) => ({ key })),
    machines,
    maxTiers: 20,
    recommendedTiers: [],
    tiers: saved.tiers.map((t: TierValues) => ({
      ...t,
      machines: machines.map((m) => {
        const row = m.agents.find((a) => a.agent === t.agent)
        const missing: TierMissing[] = []
        if (!row) missing.push('agent')
        else if (row.keyReason) missing.push('key')
        else {
          if (t.model && !row.models.includes(t.model)) missing.push('model')
          if (t.effort && !row.efforts.includes(t.effort)) missing.push('effort')
        }
        return { machineId: m.machineId, machineName: m.machineName, online: m.online, available: !missing.length, missing, ...(missing[0] === 'key' ? { keyReason: row?.keyReason } : {}) }
      }),
    })),
  }
}

export const mockDispatchPolicy = {
  async get(): Promise<DispatchPolicyState> {
    return view()
  },
  async put(expectedRevision: number, policy: DispatchPolicyDraft): Promise<DispatchPolicyState> {
    if (expectedRevision !== revision) {
      const { DispatchPolicyError } = await import('./dispatchPolicy')
      throw new DispatchPolicyError('conflict', view())
    }
    if (policy.defaultTier && !policy.tiers.some((row) => row.key === policy.defaultTier)) policy = { ...policy, defaultTier: '' }
    const { DispatchPolicyError } = await import('./dispatchPolicy')
    const removed = saved.tiers.filter((row) => !policy.tiers.some((next) => next.key === row.key)).map((row) => row.key)
    const refs = removed.flatMap((key) => IN_USE[key] ?? [])
    if (refs.length) throw new DispatchPolicyError('tier_in_use', undefined, refs)
    saved = JSON.parse(JSON.stringify(policy)) as DispatchPolicyDraft
    for (const row of saved.tiers) { if (!row.key) row.key = `dt_${crypto.randomUUID().replace(/-/g, '')}` }
    revision += 1
    return view()
  },
}
