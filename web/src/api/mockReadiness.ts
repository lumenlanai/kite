// 预览 / 视觉门用的就绪检查夹具（只在 dev 的 mock 分支存在，生产构建会摇掉）。
// 用 ?dsr=<场景> 选择：no_key / low_balance / not_installed / no_image / ready（缺省）/ unknown / update_required / key_sync_pending / key_not_allowed / runtime_guard_unavailable / key_not_assigned（团队版：部署里有密钥、没分给这个团队）。
import type { AgentReadiness, ReadinessItem } from '../wire/events'
import { mockDeepseekCatalog } from './modelOptionsMock'

export type MockReadinessScene = 'ready' | 'no_key' | 'low_balance' | 'not_installed' | 'no_image' | 'unknown' | 'update_required' | 'key_sync_pending' | 'key_not_allowed' | 'runtime_guard_unavailable' | 'key_not_assigned'

function mockScene(): MockReadinessScene {
  try {
    const v = new URLSearchParams(window.location.search).get('dsr')
    if (v === 'no_key' || v === 'low_balance' || v === 'not_installed' || v === 'no_image' || v === 'unknown' || v === 'update_required' || v === 'key_sync_pending' || v === 'key_not_allowed' || v === 'runtime_guard_unavailable' || v === 'key_not_assigned') return v
  } catch {
    // 非浏览器环境：用缺省场景。
  }
  return 'ready'
}

const OK = (id: ReadinessItem['id'], detail?: ReadinessItem['detail']): ReadinessItem => ({ id, state: 'ok', ...(detail ? { detail } : {}) })

export function mockReadiness(machineId: string, agent: string, scene: MockReadinessScene = mockScene(), now = Date.now()): AgentReadiness {
  const items: ReadinessItem[] = [OK('runtime', { version: '0.2.1' }), OK('key_bound'), OK('key_exchange'), OK('key_valid'), OK('balance', { currency: 'CNY', amount: '38.20' }), OK('catalog')]
  const set = (item: ReadinessItem) => items.splice(items.findIndex((i) => i.id === item.id), 1, item)
  switch (scene) {
    case 'no_key':
      set({ id: 'key_bound', state: 'failed', code: 'key_missing' })
      set({ id: 'key_valid', state: 'unknown' })
      set({ id: 'balance', state: 'unknown' })
      break
    case 'low_balance':
      set({ id: 'balance', state: 'failed', code: 'quota_exhausted', detail: { currency: 'CNY', amount: '0.00' } })
      break
    case 'not_installed':
      set({ id: 'runtime', state: 'failed', code: 'runtime_missing' })
      break
    case 'update_required':
      set({ id: 'runtime', state: 'failed', code: 'daemon_update_required' })
      break
    case 'key_sync_pending':
    case 'key_not_allowed':
    case 'runtime_guard_unavailable':
      set({ id: 'key_exchange', state: 'failed', code: scene })
      set({ id: 'key_valid', state: 'unknown', code: 'check_unavailable' })
      set({ id: 'balance', state: 'unknown', code: 'check_unavailable' })
      set({ id: 'catalog', state: 'unknown', code: 'check_unavailable' })
      break
    case 'key_not_assigned':
      set({ id: 'key_bound', state: 'failed', code: 'key_not_assigned' })
      set({ id: 'key_valid', state: 'unknown' })
      set({ id: 'balance', state: 'unknown' })
      break
    case 'unknown':
      set({ id: 'catalog', state: 'unknown', code: 'check_unavailable' })
      break
  }
  const imageOf = scene === 'no_image' ? 'no' : 'yes'
  const blocked = items.some((item) => item.id === 'key_exchange' && item.state === 'failed')
  return {
    version: 1,
    checkId: `rd_mock_${scene}`,
    machineId,
    agent,
    checkedAt: now,
    expiresAt: now + 600_000,
    ready: items.every((i) => i.state === 'ok'),
    items,
    catalog: blocked ? undefined : (() => {
      // ?mockModel=deepseekTwo|deepseekOne：取值是 JSON 数组、带服务商，与模型清单同一份。
      const two = mockDeepseekCatalog()
      if (two.length) return { digest: 'sha256:mock', default: { model: two[0]!.id, effort: 'high' }, models: two.map((m) => ({ id: m.id, label: m.label, efforts: ['off', 'low', 'high', 'max'], image: imageOf })) }
      return {
        digest: 'sha256:mock',
        default: { model: 'deepseek-flash', effort: 'high' },
        models: [
          { id: 'deepseek-flash', label: 'DeepSeek V4.1 Flash', efforts: ['off', 'low', 'high', 'max'], image: imageOf },
          { id: 'deepseek-v4-pro', label: 'DeepSeek V4 Pro', efforts: ['off', 'low', 'high', 'max'], image: 'unknown' },
        ],
      }
    })(),
  }
}

/** 夹具里的「现场重查」。夹具页把 mockReadinessCheck.held 置真后，一直等到页面收到 kite:mock-readiness 事件才给结果，用来看检查很慢时的样子。 */
export async function mockReadinessCheck(machineId: string, agent: string): Promise<AgentReadiness> {
  if (mockReadinessCheck.held) await new Promise((done) => window.addEventListener('kite:mock-readiness', done, { once: true }))
  return mockReadiness(machineId, agent)
}
mockReadinessCheck.held = false
