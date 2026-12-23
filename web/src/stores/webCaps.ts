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
  mcpPrivateScopes?: string[]
  ops?: boolean
  voice?: boolean
  notificationCenter?: boolean
  teamBundle?: boolean
  groups?: boolean
  projectPlans?: boolean
  bots?: boolean
}

function validPrice(p: unknown): p is ContainerPrice {
  const x = p as ContainerPrice | null
  return !!x && Number.isFinite(x.pointsPerBlock) && Number.isFinite(x.blockMinutes) && x.pointsPerBlock > 0 && x.blockMinutes > 0
}
function validAgents(a: unknown): ContainerAgentCapability[] {
  if (!Array.isArray(a)) return []
  return a.filter((x): x is ContainerAgentCapability => !!x && typeof x.agent === 'string' && Array.isArray(x.channels) && typeof x.hostedRun === 'boolean')
}

const scopeList = (a: unknown): string[] => (Array.isArray(a) ? a.filter((x): x is string => x === 'org' || x === 'team' || x === 'user') : [])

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
  // MCP 服务可否选出站电脑，以及运维接入可否选用保管应用里的凭据。
  const mcpMachineEgress = ref(false)
  const mcpCredentialVault = ref(false)
  // 问过一次、有了结论（失败也算）。密钥由谁保管会决定出不出「保险箱」页，没结论前先不出，免得冒出来又消失。
  const answered = ref(false)
  // 部署允许登记内网地址 MCP 服务的层级（org / team / user，按这个顺序）；空 = 内网地址一律不允许。
  const mcpPrivateScopes = ref<string[]>([])
  // 运维（费用 / 资源 / 操作记录与智能体运维）：relay 说有才出「运维」入口；没问到或请求失败按「没有」。
  const ops = ref(false)
  // 语音、通知中心、团队版安装包：这个部署没提供就不出入口。缺省都按「有」（保持现状）：relay 明说 false 才藏，
  // 没问到或请求失败不动它——入口先藏起来再冒出来，比一直在更扰人。
  const voice = ref(true)
  const notificationCenter = ref(true)
  const teamBundle = ref(true)
  // 群聊与项目预案：relay 明说有才出入口（新建菜单里的「群聊」、知识 → 文档里的项目预案）；没问到按「没有」。
  // 开发示例环境里一开始就是有的（不等能力位问回来）；?groupsCaps=off 看都没有的样子。
  const mockGroups = import.meta.env.DEV && config.mock && new URLSearchParams(location.search).get('groupsCaps') !== 'off'
  const groups = ref(mockGroups)
  const projectPlans = ref(mockGroups)
  // 自动化（能力位 bots.v1）：relay 明说有才出顶栏「自动化」入口；没问到按「没有」。开发示例环境里一开始就是有的，?botsCaps=off 看没有的样子。
  const bots = ref(import.meta.env.DEV && config.mock && new URLSearchParams(location.search).get('botsCaps') !== 'off')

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
    if (Array.isArray(p.mcpPrivateScopes)) mcpPrivateScopes.value = scopeList(p.mcpPrivateScopes)
    if (typeof p.ops === 'boolean') ops.value = p.ops
    if (typeof p.voice === 'boolean') voice.value = p.voice
    if (typeof p.notificationCenter === 'boolean') notificationCenter.value = p.notificationCenter
    if (typeof p.teamBundle === 'boolean') teamBundle.value = p.teamBundle
    if (typeof p.groups === 'boolean') groups.value = p.groups
    if (typeof p.projectPlans === 'boolean') projectPlans.value = p.projectPlans
    if (typeof p.bots === 'boolean') bots.value = p.bots
  }

  /**
   * 问一次网页特性字典；失败按「没有」，不抛错。
   * 开发 mock 下没被手动设置过就当作开着；?containerScenario=platformOff|containersOff|priceChanged|filing 切换容器相关的场景。
   */
  async function load(): Promise<void> {
    if (import.meta.env.DEV && config.mock) {
      // 示例环境里密钥默认由自带的保险箱保管，也能选出站电脑；?mcpCaps=keeper 看装了密钥保管应用的样子，off 看不能选出站电脑的样子。
      const mcpCaps = new URLSearchParams(location.search).get('mcpCaps')
      const off = mcpCaps === 'off'
      mcpMachineEgress.value = !off
      mcpCredentialVault.value = mcpCaps === 'keeper'
      // ?mcpScopes=org,team,user 看放宽后的样子；默认只允许组织层（团队版的默认值）；?mcpCaps=off 一层都不允许。
      mcpPrivateScopes.value = off ? [] : scopeList((new URLSearchParams(location.search).get('mcpScopes') ?? 'org').split(','))
      // ?groupsCaps=off 看群聊与项目预案入口都没有的样子。
      const groupsOff = new URLSearchParams(location.search).get('groupsCaps') === 'off'
      groups.value = !groupsOff
      projectPlans.value = !groupsOff
      bots.value = new URLSearchParams(location.search).get('botsCaps') !== 'off'
      answered.value = true
      ops.value = true // 开发示例环境里运维页与入口一直开着（接口由视觉门脚本拦截供数）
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
      const data = (await resp.json()) as Partial<ContainerFeatures> & { mcpMachineEgress?: boolean; mcpCredentialVault?: boolean; mcpPrivateScopes?: unknown; ops?: boolean; voice?: boolean; notificationCenter?: boolean; teamBundle?: boolean; groups?: boolean; projectPlans?: boolean; bots?: boolean }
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
      mcpPrivateScopes.value = scopeList(data.mcpPrivateScopes)
      ops.value = data.ops === true
      if (typeof data.voice === 'boolean') voice.value = data.voice
      if (typeof data.notificationCenter === 'boolean') notificationCenter.value = data.notificationCenter
      if (typeof data.teamBundle === 'boolean') teamBundle.value = data.teamBundle
      groups.value = data.groups === true
      projectPlans.value = data.projectPlans === true
      bots.value = data.bots === true
    } catch {
      cloudServers.value = false
      dshContainers.value = false
      containerPlatform.value = false
      containerPower.value = false
      mcpMachineEgress.value = false
      mcpCredentialVault.value = false
      mcpPrivateScopes.value = []
      ops.value = false
      groups.value = false
      projectPlans.value = false
      bots.value = false
    } finally {
      answered.value = true
    }
  }

  return { cloudServers, dshContainers, containerPlatform, platformModelFiling, containerPrice, containerAgents, containerPower, mcpMachineEgress, mcpCredentialVault, answered, mcpPrivateScopes, ops, voice, notificationCenter, teamBundle, groups, projectPlans, bots, apply, load }
})
