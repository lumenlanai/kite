import { beforeEach, describe, expect, it } from 'vitest'
import { computed } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { useSessionSwitch } from './useSessionSwitch'
import { useAgentQuotaContext } from './useAgentQuota'
import { useFleetStore } from '../stores/fleet'
import { snapshotText } from '../util/modelSnapshot'
import type { Machine, Session } from '../wire/view'

// 评审插单：mac 上 codex 模型未知时，页头缺模型 / 额度 / 切换入口。三件事互相独立：
// 模型未知只是「模型」那一项写「未知 + 原因」，切换入口与额度都不看模型是否读得到。
const session = (ro: Session['runtimeOptions']): Session =>
  ({
    id: 's1',
    machineId: 'm1',
    agent: 'codex',
    vendor: 'codex',
    kind: 'agent',
    tui: true,
    switchModel: { available: true },
    runtimeOptions: ro,
  }) as unknown as Session

beforeEach(() => {
  setActivePinia(createPinia())
  useFleetStore().machines = [{ id: 'm1', online: true, owned: true, agents: [] } as unknown as Machine]
})

const unknown = { model: '', effort: 'medium', modelUnknown: 'evidence_pending' } as Session['runtimeOptions']
const known = { model: 'gpt-5.5', effort: 'medium' } as Session['runtimeOptions']

describe('模型读不到时', () => {
  it('页头 / 输入框按钮仍有字：「模型未知」，深度照常显示', () => {
    const snap = snapshotText({ runtimeOptions: unknown })
    expect(snap.label).not.toBe('')
    expect(snap.modelUnknown).toBe(true)
    expect(snap.label).toContain('模型未知')
    expect(snap.label).toContain(' · ')
  })

  it('切换入口照常可用：由 relay 的 switchModel.available 决定，与模型读不读得到无关', () => {
    for (const ro of [unknown, known]) {
      const s = computed(() => session(ro))
      const sw = useSessionSwitch(s, { agentName: computed(() => 'Codex'), busy: computed(() => false), ended: computed(() => false), offline: computed(() => false), now: { value: Date.now() } })
      expect(sw.entry.value).toBe('ready')
    }
  })

  it('额度取数的上下文不看模型：模型未知与已知给出同一份', () => {
    const a = useAgentQuotaContext(() => session(unknown))
    const b = useAgentQuotaContext(() => session(known))
    expect(a.value).not.toBeNull()
    expect(a.value).toEqual(b.value)
  })
})
