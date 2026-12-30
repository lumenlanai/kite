// 派活分档的 mock（只在 dev 的 mock 分支被调用）：内存里一份，按机群快照里各智能体自报的清单算各台机器的可选项。
import { tierAvailability, type DispatchPolicyState, type MachineOptions, type TierValues } from './dispatchPolicy'
import { config } from './config'
import { useFleetStore } from '../stores/fleet'

// i18n-allow-block: 示例账号的用户数据（档位名、用途、行动名），只在 dev 的 mock 分支存在
const SEED: Pick<DispatchPolicyState, 'defaultTier'> & { tiers: TierValues[] } = {
  tiers: [
    { key: 'implement', label: '后台实现', description: '实现接口、修复缺陷与维护服务端代码', agent: 'codex', model: 'gpt-5.5', effort: 'medium' },
    { key: 'dt_mock_ui', label: '界面', description: '页面、交互与视觉打磨，需要截图核对', agent: 'claude', model: 'opus', effort: 'medium' },
    { key: 'review', label: '', description: '', agent: 'claude', model: 'opus', effort: 'high' },
    { key: 'dt_mock_sec', label: '安全评审', description: '权限、凭据与对外接口的安全把关', agent: '', model: '', effort: '' },
    { key: 'chore', label: '', description: '', agent: 'claude', model: 'haiku', effort: '' },
  ],
  defaultTier: 'implement',
}

// ?mockKey= 时多一档用 DeepSeek 的，用来看「不可用 N 台」悬浮里的真实原因。
const DEEPSEEK_TIER: TierValues = { key: 'dt_mock_ds', label: '低成本批量', description: '批量整理与低风险的重复活', agent: 'deepseek', model: '', effort: '' }
// i18n-allow-block-end

// 示例机群里没有自报清单的智能体：给 claude / codex 配一份像样的；有自报清单的（mockFeed 里的几台）按它们自己的来，自然就有「部分可用」。
const MOCK_MODELS: Record<string, string[]> = { claude: ['sonnet', 'opus', 'haiku'], codex: ['gpt-5.5'] }
const MOCK_EFFORTS: Record<string, string[]> = { claude: ['low', 'medium', 'high', 'xhigh'], codex: ['low', 'medium', 'high'] }

// 不带 ?mockTiers=1 时示例账号没有设置分档：与没有这个功能时一致。
const saved: typeof SEED = config.mockTiers ? { ...SEED, tiers: config.mockKey ? [...SEED.tiers, DEEPSEEK_TIER] : SEED.tiers } : { tiers: [], defaultTier: '' }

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
    revision: config.mockTiers ? 1 : 0,
    defaultTier: saved.defaultTier,
    machines,
    tiers: saved.tiers.map((row) => ({ ...row, machines: tierAvailability(row, machines) })),
  }
}

export const mockDispatchPolicy = {
  async get(): Promise<DispatchPolicyState> {
    return view()
  },
}
