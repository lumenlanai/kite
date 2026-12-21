// 可选模型的 mock（只在 dev 的 mock 分支被调用）。单独成文件、不依赖 workflows，避免 mock 路径上多出异步的动态加载。
import { config } from './config'
import type { Machine } from '../wire/view'
import type { ModelCatalogOption } from '../wire/modelKey'
import type { EffortOption, ModelOption } from './workflows'

/** 真服务端开放选模型的智能体（与 relay 的 wire.InteractiveModelSupported 同口径）。 */
const MOCK_MODEL_AGENTS = ['claude', 'codex']

/** ?mockModel=opencode 时 OpenCode 按模型给的档位（与 relay 的 effortOptions[].modelEfforts 同形）：有档位 / 没有档位 / 只有低和高两档。 */
const MOCK_OPENCODE_EFFORTS: Record<string, string[]> = {
  'opencode/deepseek-v4.1-flash-free': ['low', 'high', 'max'],
  'opencode/mimo-v2.6-flash-free': [],
  'opencode/glm-5-flash-free': ['low', 'high'],
  'zai-coding-plan/glm-5.3': ['low', 'medium', 'high'],
  'zai-coding-plan/glm-5.3-flash': ['low', 'medium'],
  'deepseek/deepseek-v4.1': ['low', 'high', 'max'],
}

/**
 * ?mockModel=deepseekTwo|deepseekOne：DeepSeek 报两个服务商 / 只有一个服务商。取值是 JSON 数组 ["服务商","模型"]，id 与就绪检查 catalog 里的 id 同一份。
 * [服务商, 模型, 显示名]
 */
const DEEPSEEK_TWO: ReadonlyArray<readonly [string, string, string]> = [
  ['deepseek-official', 'deepseek-v4-flash', 'DeepSeek V4 Flash'],
  ['deepseek-official', 'deepseek-v4-pro', 'DeepSeek V4 Pro'],
  ['siliconflow', 'deepseek-v4-flash', 'DeepSeek V4 Flash'],
  ['siliconflow', 'deepseek-v4-pro', 'DeepSeek V4 Pro'],
  ['siliconflow', 'qwen3-coder-480b', 'Qwen3 Coder 480B'],
]
export function mockDeepseekCatalog(): { id: string; label: string }[] {
  const mode = config.mockModelMode
  if (!mode.startsWith('deepseek')) return []
  const rows = mode === 'deepseekOne' ? DEEPSEEK_TWO.filter((r) => r[0] === 'deepseek-official') : DEEPSEEK_TWO
  return rows.map(([p, m, label]) => ({ id: JSON.stringify([p, m]), label }))
}

/** mock 的目录视图（与真服务端 modelOptions 同形）：逐项带显式 provider 与模型，组与组内都保持原顺序；模型名本身带斜杠的（openrouter/anthropic/…）其余斜杠留在模型里。 */
function mockCatalog(models: readonly string[]): ModelCatalogOption[] {
  const out: ModelCatalogOption[] = []
  for (const m of models) {
    let provider = ''
    let model = m
    if (m.startsWith('[')) {
      const pair = JSON.parse(m) as string[] // DeepSeek：["服务商","模型"]
      provider = pair[0] ?? ''
      model = pair[1] ?? m
    } else {
      const i = m.indexOf('/')
      if (i > 0) {
        provider = m.slice(0, i)
        model = m.slice(i + 1)
      }
    }
    if (provider) out.push({ key: m, provider, providerLabel: provider, model })
  }
  return out
}

/**
 * mock：按机群快照里各智能体自报的 models 造一份与真服务端同形的清单。
 * ?mockModel=old 扮演机器上的接入程序还不认模型（清单收空、标「需要更新」）；?mockModel=none 扮演什么都没有的老服务端；
 * ?mockModel=failed 扮演「读过、没读成」（claude 笼统说法，codex 没登录），好看「读不到 + 重新读取」那一行。
 */
export function buildMockModelOptions(machines: readonly Machine[]): ModelOption[] {
  const mode = config.mockModelMode
  if (mode === 'none') return []
  return machines.flatMap((m) =>
    (m.supportedAgents ?? [])
      .filter((a) => a.installed)
      .map((a) => {
        // 默认不开放 OpenCode（与基线一致）；只有 ?mockModel=opencode* 才按真服务端的口径给它一行。
        // DeepSeek：装好了但还用不了时，与真服务端同形——没配密钥 = 读过没读成（reason=dsh_key_missing），
        // 云鸢要更新 = upgradeRequired；否则按自报的清单给。
        if (a.name === 'deepseek') {
          const key = a.status === 'dsh_key_missing'
          const upd = a.status === 'dsh_update_required'
          const listed = key || upd ? [] : [...(a.models ?? [])]
          const catalog = mockCatalog(listed)
          return { machineId: m.id, agent: a.name, online: m.online, models: listed, upgradeRequired: upd, supported: true, readState: key ? 'failed' : upd ? 'never' : 'ok', reason: key ? 'dsh_key_missing' : '', ...(catalog.length ? { modelOptions: catalog } : {}) } as ModelOption
        }
        const oc = a.name === 'opencode' && mode.startsWith('opencode')
        const open = MOCK_MODEL_AGENTS.includes(a.name) || oc
        const reported = open ? [...(a.models ?? [])] : []
        // OpenCode：?mockModel=opencodeOld 扮演接入程序太旧（本可选、要先更新）；opencodeV1 扮演 1.x（这家这台电脑不开放）。
        if (oc) {
          const upgrade = mode === 'opencodeOld'
          const v1 = mode.startsWith('opencodeV1')
          // 2.x：多一份按厂商分好的清单（?mockModel=opencodeOneGroup 只有一个厂商，界面回到平铺）；1.x：这家这台电脑不开放，原因码 version_unsupported。
          const catalog = !upgrade && !v1 ? mockCatalog(reported) : []
          return {
            machineId: m.id, agent: a.name, online: m.online, models: upgrade || v1 ? [] : reported, upgradeRequired: upgrade, supported: !v1,
            readState: upgrade || v1 ? 'never' : 'ok', reason: v1 ? 'version_unsupported' : '',
            ...(catalog.length ? { modelOptions: catalog } : {}),
          } as ModelOption
        }
        const old = mode === 'old' && reported.length > 0
        const failed = mode === 'failed' && open
        const listed = old || failed || mode === 'reading' ? [] : reported
        // 与真服务端同口径：只有核实过的模型才带附注（claude 的 Haiku：没有深度可调、不支持权限档「自动」）。
        const fixed = a.name === 'claude' ? listed.filter((x) => /^(claude-)?haiku/.test(x)) : []
        return {
          ...(fixed.length ? { modelEfforts: Object.fromEntries(fixed.map((x) => [x, []])), modelNotes: Object.fromEntries(fixed.map((x) => [x, { autoPermission: false }])) } : {}),
          machineId: m.id, agent: a.name, online: m.online, models: listed, upgradeRequired: old, supported: open,
          defaultModel: a.defaultModel,
          readState: mode === 'reading' || mode === 'updating' ? 'reading' : failed ? 'failed' : reported.length > 0 ? 'ok' : 'never',
          reason: failed && a.name === 'codex' ? 'needs_login' : '',
        } as ModelOption
      }),
  )
}

/** mock：交互会话可选的深度。与模型同口径——只对开放的家给，清单取各智能体自报的 efforts。 */
export function buildMockEffortOptions(machines: readonly Machine[]): EffortOption[] {
  return machines.flatMap((m) =>
    (m.supportedAgents ?? [])
      .filter((a) => a.installed)
      .map((a) => {
        if (a.name === 'opencode' && config.mockModelMode.startsWith('opencode')) {
          const modelEfforts = config.mockModelMode === 'opencode' ? { ...MOCK_OPENCODE_EFFORTS } : undefined
          return { machineId: m.id, agent: a.name, online: m.online, companion: [], ...(modelEfforts ? { modelEfforts } : {}) }
        }
        const open = MOCK_MODEL_AGENTS.includes(a.name)
        const reported = open && !['reading', 'failed', 'unsupported'].includes(config.mockModelMode) ? [...(a.efforts ?? [])] : []
        return { machineId: m.id, agent: a.name, online: m.online, companion: reported, managed: reported, defaultEffort: a.defaultEffort }
      }),
  )
}
