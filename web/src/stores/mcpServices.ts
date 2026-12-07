// 「MCP 服务」「Skill」两块面板共用的一份数据：对我生效的服务与 Skill（GET /v1/mcp/effective）。
// 两块面板各自挂载、各自刷新，但读的是同一份，改完任何一件事都只重读一次。
// off = 部署关闭了这个功能：两块面板整体不出现。
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { isFeatureOff, mcpApi } from '../api/mcpServicesApi'
import type { MCPServiceView, SkillView } from '../api/mcpServices'

export const useMcpServicesStore = defineStore('mcpServices', () => {
  const services = ref<MCPServiceView[]>([])
  const skills = ref<SkillView[]>([])
  /** 个人层可登记服务数的上限与已用；没设上限时没有。 */
  const serviceLimit = ref<{ used: number; max: number } | null>(null)
  /** 部署管理员才为真：「调用上限」按钮据此出现。 */
  const limitsManageable = ref(false)
  const phase = ref<'idle' | 'loading' | 'ready' | 'failed' | 'off'>('idle')
  let seq = 0

  /** 重读一遍；已经有数据时不换成「加载中」，列表原地更新。 */
  async function load() {
    const mine = ++seq
    if (phase.value !== 'ready') phase.value = 'loading'
    try {
      const v = await mcpApi.effective()
      if (mine !== seq) return
      services.value = v.services ?? []
      skills.value = v.skills ?? []
      const lim = v.limits?.services
      serviceLimit.value = lim && lim.max > 0 ? lim : null
      limitsManageable.value = v.limitsManageable === true
      phase.value = 'ready'
    } catch (e) {
      if (mine !== seq) return
      phase.value = isFeatureOff(e) ? 'off' : phase.value === 'ready' ? 'ready' : 'failed'
    }
  }
  /** 第一次挂载的面板读一次；后挂载的面板直接用现成的。 */
  function ensure() {
    if (phase.value === 'idle' || phase.value === 'failed') void load()
  }
  const serviceById = (id: string) => services.value.find((s) => s.id === id)
  /** 选 Skill 用到的工具时可选的 `服务/工具`：只列已登记且我能用到的。 */
  const toolRefs = computed(() =>
    services.value.filter((s) => s.state === 'enabled' && s.access !== 'shadowed').flatMap((s) => s.tools.filter((x) => x.access !== 'blocked').map((x) => `${s.name}/${x.name}`)),
  )

  return { services, skills, serviceLimit, limitsManageable, phase, load, ensure, serviceById, toolRefs }
})
