// 网页能力位：relay 按部署开关 / 运营开关告诉网页「哪些入口现在可用」。
// 添加设备的弹框据此决定显示几张卡：云主机 / 云服务器两张看 cloudServers，容器看 dshContainers；
// 容器的单价看 containerPrice，两组卡片的 ✓ / — 看 containerAgents，一键使用能不能选看 containerPlatform。
// 来自 GET /features（与其它网页接口同一登录态）：没问到或请求失败一律按「没有」，
// 入口先藏起来，不弹错误。
import { defineStore } from 'pinia'
import { ref } from 'vue'
import { config } from '../api/config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import type { ContainerAgentCapability, ContainerFeatures } from '../wire/events'

export interface ContainerPrice {
  pointsPerBlock: number
  blockMinutes: number
  priceVersion?: number
}

export interface PlatformModelFiling {
  model: string
  filingNo: string
}

export interface WebCapsPatch {
  cloudServers?: boolean
  dshContainers?: boolean
  containerPlatform?: boolean
  platformModelFiling?: PlatformModelFiling | null
  containerPrice?: ContainerPrice | null
  containerAgents?: ContainerAgentCapability[]
  containerPower?: boolean
  mcpMachineEgress?: boolean
  mcpCredentialVault?: boolean
}

function validPrice(p: unknown): p is ContainerPrice {
  const x = p as ContainerPrice | null
  return !!x && Number.isFinite(x.pointsPerBlock) && Number.isFinite(x.blockMinutes) && x.pointsPerBlock > 0 && x.blockMinutes > 0
}
function validAgents(a: unknown): ContainerAgentCapability[] {
  if (!Array.isArray(a)) return []
  return a.filter((x): x is ContainerAgentCapability => !!x && typeof x.agent === 'string' && Array.isArray(x.channels) && typeof x.hostedRun === 'boolean')
}

export const useWebCapsStore = defineStore('webCaps', () => {
  const cloudServers = ref(false)
  let settled = false
  const dshContainers = ref(true)
  const containerPlatform = ref(true)
  const platformModelFiling = ref<PlatformModelFiling | null>(null)
  const containerPrice = ref<ContainerPrice | null>(null)
  const containerAgents = ref<ContainerAgentCapability[]>([])
  // 云电脑开机 / 重启 / 改名：relay 说有才有；没说就退回只有「开始对话 / 停止」的现状。
  const containerPower = ref(false)
  // MCP 服务：能不能选「从哪里访问」的电脑、绑定时能不能从保险箱选凭据。没问到就当没有，入口不出现。
  const mcpMachineEgress = ref(false)
  const mcpCredentialVault = ref(false)

  function apply(p: WebCapsPatch) {
    settled = true
    if (typeof p.cloudServers === 'boolean') cloudServers.value = p.cloudServers
    if (typeof p.dshContainers === 'boolean') dshContainers.value = p.dshContainers
    if (typeof p.containerPlatform === 'boolean') containerPlatform.value = p.containerPlatform
    if (p.platformModelFiling !== undefined) platformModelFiling.value = p.platformModelFiling
    if (p.containerPrice !== undefined) containerPrice.value = p.containerPrice
    if (p.containerAgents !== undefined) containerAgents.value = p.containerAgents
    if (typeof p.containerPower === 'boolean') containerPower.value = p.containerPower
    if (typeof p.mcpMachineEgress === 'boolean') mcpMachineEgress.value = p.mcpMachineEgress
    if (typeof p.mcpCredentialVault === 'boolean') mcpCredentialVault.value = p.mcpCredentialVault
  }

  /**
   * 问一次网页特性字典；失败按「没有」，不抛错。
   * 开发 mock 下没被手动设置过就当作开着；?containerScenario=platformOff|containersOff|priceChanged|filing 切换容器相关的场景。
   */
  async function load(): Promise<void> {
    if (import.meta.env.DEV && config.mock) {
      // 示例环境里 MCP 的两项默认都有；?mcpCaps=off 看都没有的样子。
      const off = new URLSearchParams(location.search).get('mcpCaps') === 'off'
      mcpMachineEgress.value = !off
      mcpCredentialVault.value = !off
      if (settled) return
      const { mockContainerFeatureScenarios } = await import('../api/containersMock')
      const name = new URLSearchParams(location.search).get('containerScenario') ?? 'default'
      const f = (mockContainerFeatureScenarios as Record<string, ContainerFeatures>)[name] ?? mockContainerFeatureScenarios.default
      apply(f)
      return
    }
    try {
      const token = await accessToken()
      const resp = await fetch(`${config.apiBase}/features`, { headers: { Authorization: `Bearer ${token}` } })
      if (!resp.ok) throw new Error('features')
      const data = (await resp.json()) as Partial<ContainerFeatures> & { mcpMachineEgress?: boolean; mcpCredentialVault?: boolean }
      cloudServers.value = data.cloudServers === true
      dshContainers.value = data.dshContainers === true
      containerPlatform.value = data.containerPlatform === true
      const f = data.platformModelFiling
      platformModelFiling.value = f && typeof f.model === 'string' && typeof f.filingNo === 'string' ? { model: f.model, filingNo: f.filingNo } : null
      containerPrice.value = validPrice(data.containerPrice) ? data.containerPrice : null
      containerAgents.value = validAgents(data.containerAgents)
      containerPower.value = data.containerPower === true
      mcpMachineEgress.value = data.mcpMachineEgress === true
      mcpCredentialVault.value = data.mcpCredentialVault === true
    } catch {
      cloudServers.value = false
      dshContainers.value = false
      containerPlatform.value = false
      containerPower.value = false
      mcpMachineEgress.value = false
      mcpCredentialVault.value = false
    }
  }

  return { cloudServers, dshContainers, containerPlatform, platformModelFiling, containerPrice, containerAgents, containerPower, mcpMachineEgress, mcpCredentialVault, apply, load }
})
