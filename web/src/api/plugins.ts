// 插件：智能体能力的唯一管理入口（设计稿 D-PLUG §3.3 / §3.5）。
// 三种形态：插件包（官方 / 云端自带 / 第三方）、自建 · 服务（原「MCP 服务」）、自建 · 说明（原「Skills」）。
// 自建插件只是读时投影：正式接线时 saveService / saveGuide / signIn / checkService 转调 mcpServicesApi 的原接口
// （add / patch / addSkill / patchSkill / bindStart / bindToken），这里统一成插件的说法，界面上不出现内部工具名与名称前缀。
// 开发示例环境（?mock=1）由 pluginsMock.ts 给同形数据；?plugins=empty 看空态。
import { config } from './config'
import type { LocalText, OpsPolicy, OpsToolView } from '../wire/events'

export type PluginKind = 'package' | 'custom_tools' | 'custom_guide'
export type PluginSource = 'official' | 'builtin' | 'third_party' | 'custom'
export type PluginState = 'active' | 'disabled' | 'installing' | 'failed' | 'revoked' | 'broken'
/** 自建服务的登录情况：取自原服务的绑定状态。 */
export type PluginCredentialState = 'ready' | 'needs_binding' | 'expired' | 'none'

export interface PluginRunOn {
  kind: 'cloud' | 'machine' | 'remote'
  machineName?: string
}

/** 插件自带的轻量卡片：只有四种固定样式（设计稿 §3.3 PluginCard）。 */
export type PluginCard =
  | { kind: 'stat'; title: LocalText; value: string; unit?: LocalText; note?: LocalText }
  | { kind: 'status'; title: LocalText; tone: 'ok' | 'warn' | 'bad'; label: LocalText; note?: LocalText }
  | { kind: 'list'; title: LocalText; rows: { label: string; note?: LocalText }[] }
  | { kind: 'actions'; title: LocalText; buttons: LocalText[] }

export interface PluginCustom {
  endpointHost?: string
  authKind?: 'none' | 'token' | 'oauth'
  egress?: { machineName: string } | null
  audience: { scope: 'user' | 'team'; name?: string; members?: number }
  /** 自建 · 说明 */
  when?: string
  body?: string
  toolRefs?: { plugin: LocalText; tool: LocalText }[]
}

export interface PluginView {
  installId: string
  kind: PluginKind
  name: LocalText
  description: LocalText
  /** 发现与筛选用：ops = 运维；product = 灵澜产品；other = 办公与协作；custom = 自建。 */
  category: 'ops' | 'product' | 'other' | 'custom'
  /** 它对应的服务号（wire `PluginView.serviceId`）：运维页按它认每一家服务，两边互相跳转都用它。 */
  serviceId?: string
  source: PluginSource
  publisher?: string
  version?: string
  availableVersion?: string
  state: PluginState
  credentialState: PluginCredentialState
  runOn: PluginRunOn
  /** 自建服务读不到工具时为 true（服务连不上）。 */
  unreachable?: boolean
  tools: OpsToolView[]
  policy?: OpsPolicy
  hosts?: string[]
  credentialName?: LocalText
  cards?: PluginCard[]
  custom?: PluginCustom
  /** 最近使用的一句摘要。 */
  recent?: LocalText
}

/** 官方目录的一条：插件页「可添加」区的一行。已添加的带 installId，点它直接进详情。 */
export interface PluginListing {
  /** 目录里的名字（inspect 时原样传回）。 */
  id: string
  name: LocalText
  description: LocalText
  /** 与 wire 同值：ops 运维 / product 灵澜产品 / other 办公与协作。「全部」页签按它分节。 */
  category: 'ops' | 'product' | 'other'
  source: 'official' | 'builtin'
  installId?: string
  version: string
}
/** 目录的一页：搜索与分类在服务端做，到底时用 nextCursor 取下一页。 */
export interface PluginCatalogPage {
  items: PluginListing[]
  nextCursor?: string
}
export interface PluginCatalogQuery {
  q?: string
  category?: 'all' | 'ops' | 'product' | 'other'
  cursor?: string
}

/** 安装前读到的东西（官方目录或第三方地址）：确认页照着它写。 */
export interface PluginInstallPreview {
  name: LocalText
  version: string
  source: 'official' | 'third_party'
  publisher: string
  runOptions: ('cloud' | 'machine')[]
  machines: string[]
  tools: OpsToolView[]
  policy: OpsPolicy
  credential?: LocalText
  hosts: string[]
}

/** 「接入我自己的服务」表单。内部的名称前缀由服务端按地址生成，不让人填。 */
export interface PluginServiceInput {
  displayName: string
  endpoint: string
  authKind: 'auto' | 'none' | 'token' | 'oauth'
  token?: string
  /** '' = 经云鸢访问，否则是电脑名。 */
  egressMachine: string
  audience: 'user' | 'team'
  team?: string
  policy?: OpsPolicy
}
/** 检查服务后读到的：它能做的事与实际的登录方式。 */
export interface PluginServiceCheck { tools: OpsToolView[]; policy: OpsPolicy; authKind: 'none' | 'token' | 'oauth' }

/** 「写一份说明」表单。会用到的能力按「插件 · 能力」选，ref 只在内部流转。 */
export interface PluginGuideInput { title: string; when: string; body: string; refs: string[]; audience: 'user' | 'team'; team?: string }
export interface PluginAbilityRef { ref: string; plugin: LocalText; tool: LocalText }

/** 可选的电脑（运行位置 / 访问来源）。 */
export interface PluginMachine { name: string; online: boolean }

/** 更新前后能做的事的差异（设计稿 §2.2 PluginDiff）。 */
export interface PluginDiffLine { change: 'added' | 'removed' | 'stricter'; label: LocalText; note?: LocalText }

const mocked = () => import.meta.env.DEV && config.mock
async function mock() {
  return (await import('./pluginsMock')).mockPlugins
}
function unavailable(): never {
  // 正式接口随核心库 K-BE 路落地；设计分支只接示例数据。
  throw new Error('plugins api not wired')
}

export const pluginsApi = {
  async list(): Promise<PluginView[]> {
    if (mocked()) return (await mock()).list()
    return unavailable()
  },
  async catalog(q: PluginCatalogQuery = {}): Promise<PluginCatalogPage> {
    if (mocked()) return (await mock()).catalog(q)
    return unavailable()
  },
  async preview(which: 'official' | 'third_party', listing?: PluginListing): Promise<PluginInstallPreview> {
    if (mocked()) return (await mock()).preview(which, listing)
    return unavailable()
  },
  async upgradeDiff(id: string): Promise<PluginDiffLine[]> {
    if (mocked()) return (await mock()).upgradeDiff(id)
    return unavailable()
  },
  async setState(id: string, state: 'active' | 'disabled'): Promise<PluginView> {
    if (mocked()) return (await mock()).setState(id, state)
    return unavailable()
  },
  async upgrade(id: string): Promise<PluginView> {
    if (mocked()) return (await mock()).upgrade(id)
    return unavailable()
  },
  async uninstall(id: string): Promise<void> {
    if (mocked()) return (await mock()).uninstall(id)
    return unavailable()
  },
  async install(preview: PluginInstallPreview, runOn: PluginRunOn): Promise<PluginView> {
    if (mocked()) return (await mock()).install(preview, runOn)
    return unavailable()
  },
  async setPolicy(id: string, policy: OpsPolicy): Promise<PluginView> {
    if (mocked()) return (await mock()).setPolicy(id, policy)
    return unavailable()
  },
  async setRunOn(id: string, runOn: PluginRunOn): Promise<PluginView> {
    if (mocked()) return (await mock()).setRunOn(id, runOn)
    return unavailable()
  },
  async machines(): Promise<PluginMachine[]> {
    if (mocked()) return (await mock()).machines()
    return unavailable()
  },
  async teams(): Promise<string[]> {
    if (mocked()) return (await mock()).teams()
    return unavailable()
  },
  async checkService(input: PluginServiceInput): Promise<PluginServiceCheck> {
    if (mocked()) return (await mock()).checkService(input)
    return unavailable()
  },
  async saveService(input: PluginServiceInput, id?: string): Promise<PluginView> {
    if (mocked()) return (await mock()).saveService(input, id)
    return unavailable()
  },
  async abilityRefs(): Promise<PluginAbilityRef[]> {
    if (mocked()) return (await mock()).abilityRefs()
    return unavailable()
  },
  async guideRefs(id: string): Promise<string[]> {
    if (mocked()) return (await mock()).guideRefs(id)
    return unavailable()
  },
  async saveGuide(input: PluginGuideInput, id?: string): Promise<PluginView> {
    if (mocked()) return (await mock()).saveGuide(input, id)
    return unavailable()
  },
  /** 登录：每人用自己账号的服务返回登录页地址（新窗口打开）；填令牌的服务直接存好。 */
  async signIn(id: string, token?: string): Promise<{ authorizeUrl?: string; plugin?: PluginView }> {
    if (mocked()) return (await mock()).signIn(id, token)
    return unavailable()
  },
}
