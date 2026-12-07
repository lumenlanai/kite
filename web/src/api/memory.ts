import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'

/**
 * 记忆的数据面。
 *
 * 🔴 两层**分开取**：事实层是操作的确定性副产品、不可关闭；上下文层要过一次提炼、
 * 可能错、可关闭且默认关。它们的可信度不一样，界面形态也不一样（事实用表格、
 * 推断用卡片）——把两者合成一个「记忆条目」接口，界面迟早会把它们混着渲染，
 * 那正是上一轮行动页崩掉的同一种崩法。
 */

/** 上下文记忆的四类，顺序即证据强弱。 */
export type MemoryCategory = 'alias' | 'pairing' | 'habit' | 'portrait'

export const MEMORY_CATEGORIES: MemoryCategory[] = ['alias', 'pairing', 'habit', 'portrait']

export interface MemoryEvidence {
  kind: string
  id: string
  label?: string
  at?: string
}

export interface MemoryDirectory {
  folder: string
  name: string
  purpose?: string
  scenes: string[]
  keywords: string[]
  revision: number
  updatedAt?: string
}

export interface MemoryLibrary {
  purpose?: string
  title?: string
  folder: string
  scene: string
  kind: 'note' | 'project' | 'workspace'
  tags?: string[]
  expiresAt?: string | null
  reviewAfter?: string | null
}

export interface MemoryEntry {
  library?: MemoryLibrary
  libraryVersion?: number
  id: string
  category: MemoryCategory
  projectId?: string
  content: string
  evidence: MemoryEvidence[]
  /** kite（云鸢自动）/ session（某次会话）/ user（你）/ digest（记忆整理） */
  source: string
  sourceRef?: string
  sampleCount?: number
  /** active / disabled。停用是独立于删除的一档。 */
  state: string
  createdAt: string
  updatedAt: string
  /**
   * 被智能体读到过几次、最近一次什么时候。口径只有一个：经智能体工具检索命中、
   * 真的回给了调用方的那一次才算；用户在界面上翻看不算。云鸢记不到「读到之后有没有照着做」，
   * 所以界面只能说「读过」，不能说「用过 / 采纳过」。缺省 = 还没被读到过。
   */
  readCount?: number
  lastReadAt?: string
}

export interface MemoryFactWorkspace {
  machineId: string
  machineName?: string
  path: string
  lastUsedAt?: string
  /** 这一条现在不成立（机器不在线）。灰掉并注明，**不自动删**。 */
  stale: boolean
  /** 稳定码，文案在前端查表——relay 只回码不回文案。 */
  staleReason?: string
}

export interface MemoryFactProject {
  id: string
  displayName: string
  aliases?: string[]
  remote?: string
  workspaces: MemoryFactWorkspace[]
}

export interface MemorySettings {
  contextEnabled: boolean
  agentMachineId?: string
  agent?: string
  cadence: 'manual' | 'daily' | 'idle'
  lastRunAt?: string
  lastRunStatus?: string
  lastRunArchives?: number
  lastRunMillis?: number
  /**
   * 上一轮改了几条记忆。
   *
   * 一次自己跟它聊完的整理没有「读了多少条归档」这个概念——那一项对它只能编。
   * 说得出的是这个：这一轮改了几条。
   */
  lastRunChanges?: number
  /**
   * 上一轮是谁触发的：手动点的、按节奏自动来的、
   * 还是你自己跟它聊完的那一场。
   *
   * 后者与前两者不是同一件事：前两者是一次提炼（它自己读归档、烧一轮额度），
   * 后者是一次治理（你在场、你自己改的）。用同一行说、却说不出是哪一件，等于没说。
   */
  lastRunTrigger?: 'manual' | 'daily' | 'idle' | 'govern'
  /**
   * 这一轮整理的开始时刻，非空即「正在整理」。
   *
   * 🔴 relay 已经把陈旧的锁抹掉了（进程崩在半路时留下的那种），界面只认「有没有值」——
   * 判断陈旧这件事收敛在服务端一处，不在前端再写一遍。
   */
  digestStartedAt?: string
  revision: number
  updatedAt: string
}

export interface MemoryGuideEntry { source?: string; readWith?: { ids?: string[]; folder?: string; projectId?: string }; id: string; title: string; purpose: string; scene: string; keywords: string[]; kind: string; state: string; libraryVersion: number; reviewRequired: boolean }
export interface MemoryGuideNode {
  directory?: MemoryDirectory; folder: string; parent: string; name: string; count: number; reviewCount: number; scenes: string[]; keywords: string[]; purposes: string[]; entries: MemoryGuideEntry[]; truncated: boolean; readWith: { folder: string } }
export interface MemoryContext {
  directories?: MemoryDirectory[]
  library?: MemoryGuideNode[]
  enabled: boolean
  settings: MemorySettings
  entries: MemoryEntry[]
  counts: Record<string, number>
  /** 内网团队版：整理被什么挡住（没有工作空间、团队没有模型……）；空 = 没被挡住。 */
  digestBlockedCode?: string
}

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}` }
}

async function requestJSON<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = {
    ...(await authHeaders()),
    ...(init.body ? { 'Content-Type': 'application/json' } : {}),
    ...(init.headers ?? {}),
  }
  const resp = await fetch(`${config.apiBase}${path}`, { ...init, headers })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(text || `HTTP ${resp.status}`)
  }
  if (resp.status === 204) return undefined as T
  return (await resp.json()) as T
}

function saveValidationState<T>(key: string, value: T) {
  if (typeof sessionStorage === 'undefined') return
  sessionStorage.setItem(`kite.validation.${key}`, JSON.stringify(value))
}

function loadValidationState<T>(key: string, fallback: T): T {
  if (typeof sessionStorage === 'undefined') return fallback
  const raw = sessionStorage.getItem(`kite.validation.${key}`)
  if (!raw) return fallback
  try {
    return JSON.parse(raw) as T
  } catch {
    return fallback
  }
}

// ── mock（只在 dev 的 mock 分支存在；preview 是 PROD 构建会把它摇掉）──
// i18n-allow-block: 样本数据只在 dev 的 mock 分支存在，生产构建会把它摇掉

const mockFacts: MemoryFactProject[] = [
  {
    id: 'prj_kite',
    displayName: '云鸢 Kite',
    aliases: ['云鸢', 'kite'],
    remote: 'github.com/lumenlanai/kite',
    workspaces: [
      {
        machineId: 'm-ubuntu',
        machineName: 'ubuntu',
        path: '/home/you/Projects/kite',
        lastUsedAt: new Date(Date.now() - 2 * 3600_000).toISOString(),
        stale: false,
      },
      {
        machineId: 'm-mac',
        machineName: 'mac',
        path: '/Users/you/work/kite',
        lastUsedAt: new Date(Date.now() - 3 * 86400_000).toISOString(),
        stale: true,
        staleReason: 'machine_offline',
      },
    ],
  },
  {
    id: 'prj_robin',
    displayName: '知更 Robin',
    aliases: ['知更'],
    remote: 'github.com/example/planner',
    workspaces: [
      {
        machineId: 'm-ubuntu',
        machineName: 'ubuntu',
        path: '/home/you/Projects/robin',
        lastUsedAt: new Date(Date.now() - 26 * 3600_000).toISOString(),
        stale: false,
      },
    ],
  },
  {
    id: 'prj_notes',
    displayName: 'notes',
    workspaces: [
      {
        machineId: 'm-ubuntu',
        machineName: 'ubuntu',
        path: '/home/you/notes',
        lastUsedAt: new Date(Date.now() - 9 * 86400_000).toISOString(),
        stale: false,
      },
    ],
  },
]

const mockEntries: MemoryEntry[] = [
  {
    id: 'mem_alias_kite',
    library: { title: '云鸢的别称', purpose: '对话里说「云鸢」指的就是这个项目', folder: '工作/云鸢', scene: 'general', kind: 'note', tags: ['云鸢', '称呼'] },
    category: 'alias',
    projectId: 'prj_kite',
    content: '云鸢',
    evidence: [
      {
        kind: 'session',
        id: 's_1',
        label: '顺手把云鸢那边也改了',
        at: new Date(Date.now() - 4 * 86400_000).toISOString(),
      },
    ],
    source: 'digest',
    sampleCount: 3,
    state: 'active',
    createdAt: new Date(Date.now() - 4 * 86400_000).toISOString(),
    updatedAt: new Date(Date.now() - 4 * 86400_000).toISOString(),
  },
  {
    id: 'mem_pairing_review',
    library: { title: '验收交给谁', purpose: '分派验收类任务时参考', folder: '工作/协作分工', scene: '开发', kind: 'note', tags: ['验收', '分工'] },
    category: 'pairing',
    projectId: 'prj_kite',
    content: '「验收」这类活你通常交给 claude',
    evidence: [
      { kind: 'action', id: 'ap_1', label: '跨仓发布准备', at: new Date(Date.now() - 3 * 86400_000).toISOString() },
    ],
    source: 'digest',
    sampleCount: 8,
    state: 'active',
    createdAt: new Date(Date.now() - 3 * 86400_000).toISOString(),
    updatedAt: new Date(Date.now() - 3 * 86400_000).toISOString(),
  },
  {
    id: 'mem_habit_split',
    library: { title: '先读现状再动手', purpose: '拆任务、派活之前', folder: '工作/协作分工', scene: '开发', kind: 'note', tags: ['拆任务', '云鸢'] },
    category: 'habit',
    content: '拆任务时你习惯先让一个智能体读清楚现状，再动手',
    evidence: [
      { kind: 'session', id: 's_2', label: '读清楚 relay 的派发链路', at: new Date(Date.now() - 6 * 86400_000).toISOString() },
      { kind: 'session', id: 's_3', label: '先看看这块现在怎么写的', at: new Date(Date.now() - 8 * 86400_000).toISOString() },
    ],
    source: 'digest',
    sampleCount: 5,
    state: 'active',
    createdAt: new Date(Date.now() - 6 * 86400_000).toISOString(),
    updatedAt: new Date(Date.now() - 6 * 86400_000).toISOString(),
    readCount: 4,
    lastReadAt: new Date(Date.now() - 3 * 3600_000).toISOString(),
  },
  {
    // 智能体经工具写进来的那一种（生产形态）：依据不带时间，写进来之后又被别家智能体读过。
    id: 'mem_habit_titles',
    library: { title: '短视频标题写法', purpose: '给厨房有道 起标题时', folder: '工作/厨房有道/标题', scene: '视频创作', kind: 'note', tags: ['标题', '口播'] },
    category: 'habit',
    content: '给短视频起标题：要带当下的热词，写成戳误区的问句，让人一看就对号入座',
    evidence: [{ kind: 'session', id: 's_4', label: '厨房有道 第五期起标题' }],
    source: 'session',
    state: 'active',
    createdAt: new Date(Date.now() - 2 * 3600_000).toISOString(),
    updatedAt: new Date(Date.now() - 2 * 3600_000).toISOString(),
    readCount: 1,
    lastReadAt: new Date(Date.now() - 2 * 60_000).toISOString(),
  },
  {
    id: 'mem_portrait',
    library: { title: '我是怎样的人', purpose: '了解用户的整体偏好', folder: '关于我', scene: 'general', kind: 'note', tags: ['画像'] },
    category: 'portrait',
    content:
      '你多在下午和深夜干活。拆任务时习惯先让一个智能体读清楚现状，再动手；验收几乎从不交给写代码的那一个。跨仓的活你会一次动好几个库，而不是一个一个来。',
    evidence: [{ kind: 'digest', id: 'derived' }],
    source: 'digest',
    state: 'active',
    createdAt: new Date(Date.now() - 2 * 86400_000).toISOString(),
    updatedAt: new Date(Date.now() - 2 * 86400_000).toISOString(),
  },
]

const mockSettings: MemorySettings = {
  contextEnabled: true,
  // 🔴 这里必须是 mock 机群里**真实存在且在线**的那台（mockFeed 的 PC-A）。
  // 此前写的是 'm-ubuntu'——机群里根本没有这台机，于是 governReady 恒为 false，
  // 「让智能体整理一下」在 dev / 视觉门里永远是灰的，那个按钮的可用态一次都没验到过。
  agentMachineId: 'PC-A',
  agent: 'claude',
  cadence: 'daily',
  lastRunAt: new Date(Date.now() - 5 * 3600_000).toISOString(),
  lastRunStatus: 'ok',
  lastRunArchives: 23,
  lastRunMillis: 41_000,
  revision: 3,
  updatedAt: new Date(Date.now() - 5 * 3600_000).toISOString(),
}

export async function fetchMemoryFacts(): Promise<MemoryFactProject[]> {
  if (config.mock) return loadValidationState('memoryFacts', mockFacts)
  const data = await requestJSON<{ projects?: MemoryFactProject[] }>('/memory/facts')
  return data.projects ?? []
}

export async function fetchMemoryContext(): Promise<MemoryContext> {
  if (config.mock) {
    const settings = loadValidationState('memorySettings', mockSettings)
    const entries = settings.contextEnabled
      ? loadValidationState('memoryEntries', mockEntries)
      : []
    const counts: Record<string, number> = {}
    for (const category of MEMORY_CATEGORIES) counts[category] = 0
    for (const entry of entries) {
      if (entry.state === 'active') counts[entry.category] = (counts[entry.category] ?? 0) + 1
    }
    return { enabled: settings.contextEnabled, settings, entries, counts, directories: loadValidationState<MemoryDirectory[]>('memoryDirectories', []) }
  }
  return requestJSON<MemoryContext>('/memory/context')
}

export async function forgetMemoryWorkspace(machineId: string, path: string): Promise<void> {
  if (config.mock) {
    const projects = loadValidationState('memoryFacts', mockFacts)
    for (const project of projects) {
      project.workspaces = project.workspaces.filter(
        (ws) => !(ws.machineId === machineId && ws.path === path),
      )
    }
    saveValidationState('memoryFacts', projects)
    return
  }
  await requestJSON('/memory/workspaces', {
    method: 'DELETE',
    body: JSON.stringify({ machineId, path }),
  })
}

/** 正文上限（字符数）。与 relay 的校验同一个数字；超了 relay 回 memory_content_too_long。 */
const MEMORY_CONTENT_MAX = 2000

/** mock 里复刻 relay 对正文长度的拒绝，回的失败体与真服务同形。 */
function mockContentCheck(content: string | undefined) {
  const length = [...(content ?? '').trim()].length
  if (length > MEMORY_CONTENT_MAX) {
    throw new Error(JSON.stringify({ error: 'memory_content_too_long', field: 'content', limit: MEMORY_CONTENT_MAX, length }))
  }
}

export interface MemoryEntryPatch {
  content?: string
  state?: 'active' | 'disabled'
  /** 按字段修改：只改给出的键，没给的保持原值。网页编辑时给的是完整的一份。 */
  library?: Partial<MemoryLibrary>
  /** 可省；只有 removeEvidence 必须带。省了服务端按它读到的版本核对。 */
  expectedLibraryVersion?: number
  evidence?: MemoryEvidence[]
  /** Zero-based indices from the last read; requires expectedLibraryVersion. */
  removeEvidence?: number[]
}

export type MemoryEntryUpdate = MemoryEntry & { removedEvidence?: MemoryEvidence[] }

export async function updateMemoryEntry(
  id: string,
  patch: MemoryEntryPatch,
): Promise<MemoryEntryUpdate> {
  if (config.mock) {
    const entries = loadValidationState('memoryEntries', mockEntries)
    const hit = entries.find((entry) => entry.id === id)
    if (!hit) throw new Error('not_found')
    if (!loadValidationState('memorySettings', mockSettings).contextEnabled) throw new Error('context_memory_disabled')
    if (patch.removeEvidence !== undefined && patch.expectedLibraryVersion === undefined) throw new Error(JSON.stringify({ error: 'memory_version_required' }))
    if (patch.expectedLibraryVersion !== undefined && (hit.libraryVersion ?? 0) !== patch.expectedLibraryVersion) throw new Error(JSON.stringify({ error: 'memory_conflict', currentVersion: hit.libraryVersion ?? 0 }))
    mockContentCheck(patch.content)
    const indices = patch.removeEvidence ?? []
    if (!Array.isArray(indices) || indices.some((i) => !Number.isInteger(i) || i < 0 || i >= hit.evidence.length) || new Set(indices).size !== indices.length) throw new Error('invalid_arguments')
    const removedEvidence = hit.evidence.filter((_, i) => indices.includes(i))
    hit.evidence = hit.evidence.filter((_, i) => !indices.includes(i)).concat(patch.evidence ?? [])
    if (patch.content) hit.content = patch.content
    if (patch.state) hit.state = patch.state
    if (patch.library) hit.library = { ...(hit.library ?? { folder: 'inbox', scene: 'unclassified', kind: 'note' }), ...patch.library }
    hit.libraryVersion = (hit.libraryVersion ?? 0) + 1
    saveValidationState('memoryEntries', entries)
    return { ...hit, ...(patch.removeEvidence !== undefined ? { removedEvidence } : {}) }
  }
  return requestJSON<MemoryEntryUpdate>(`/memory/entries/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    body: JSON.stringify(patch),
  })
}

export async function deleteMemoryEntry(id: string): Promise<void> {
  if (config.mock) {
    const entries = loadValidationState('memoryEntries', mockEntries)
    saveValidationState(
      'memoryEntries',
      entries.filter((entry) => entry.id !== id),
    )
    return
  }
  await requestJSON(`/memory/entries/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

export async function saveMemorySettings(settings: {
  contextEnabled: boolean
  agentMachineId?: string
  agent?: string
  cadence: MemorySettings['cadence']
  revision: number
  purgeOnDisable?: boolean
}): Promise<MemorySettings> {
  if (config.mock) {
    const current = loadValidationState('memorySettings', mockSettings)
    const next = { ...current, ...settings, revision: current.revision + 1 }
    saveValidationState('memorySettings', next)
    if (!settings.contextEnabled && settings.purgeOnDisable) saveValidationState('memoryEntries', [])
    return next
  }
  return requestJSON<MemorySettings>('/memory/settings', {
    method: 'PUT',
    body: JSON.stringify(settings),
  })
}

/**
 * 「这一轮先停下」。
 *
 * 🔴 起得来就要停得掉，而且要在用户看得见的那个地方停：一轮整理最长跑几分钟，
 * 这几分钟里既起不了新的一轮，也不该只能干等。
 */
export async function stopMemoryDigest(): Promise<void> {
  if (config.mock) {
    const current = loadValidationState('memorySettings', mockSettings)
    saveValidationState('memorySettings', { ...current, digestStartedAt: undefined })
    return
  }
  await requestJSON('/memory/digest/stop', { method: 'POST' })
}

/** 导出一份用户拿得走的全文（判据 G14）。 */
export async function exportMemory(): Promise<unknown> {
  if (config.mock) {
    return {
      exportedAt: new Date().toISOString(),
      facts: loadValidationState('memoryFacts', mockFacts),
      context: loadValidationState('memoryEntries', mockEntries),
    }
  }
  return requestJSON('/memory/export')
}

export async function createMemoryEntry(content: string, library: MemoryLibrary): Promise<MemoryEntry> {
  if (config.mock) {
    mockContentCheck(content)
    const entry: MemoryEntry = { id: crypto.randomUUID(), category: 'habit', content, library, libraryVersion: 0, evidence: [], source: 'user', state: 'active', createdAt: new Date().toISOString(), updatedAt: new Date().toISOString() }
    const entries = loadValidationState('memoryEntries', mockEntries)
    entries.unshift(entry)
    saveValidationState('memoryEntries', entries)
    return entry
  }
  return requestJSON('/memory/entries', { method: 'POST', body: JSON.stringify({ category: 'habit', content, library }) })
}

export async function saveMemoryDirectory(directory: Omit<MemoryDirectory, 'revision'>, expectedRevision: number): Promise<MemoryDirectory> {
  if (config.mock) {
    const dirs = loadValidationState<MemoryDirectory[]>('memoryDirectories', [])
    const index = dirs.findIndex(dir => dir.folder === directory.folder)
    if ((dirs[index]?.revision ?? 0) !== expectedRevision) throw new Error('revision_conflict')
    const saved = { ...directory, revision: expectedRevision + 1 }
    if (index < 0) dirs.push(saved); else dirs[index] = saved
    saveValidationState('memoryDirectories', dirs)
    return saved
  }
  return requestJSON('/memory/directories', { method: 'PUT', body: JSON.stringify({ ...directory, expectedRevision }) })
}
export async function deleteMemoryDirectory(folder: string, expectedRevision: number): Promise<void> {
  if (config.mock) {
    const dirs = loadValidationState<MemoryDirectory[]>('memoryDirectories', [])
    const current = dirs.find(dir => dir.folder === folder)
    if (current?.revision !== expectedRevision) throw new Error('revision_conflict')
    const entries = loadValidationState('memoryEntries', mockEntries)
    if (entries.some(entry => entry.library?.folder === folder || entry.library?.folder.startsWith(folder + '/')) || dirs.some(dir => dir.folder.startsWith(folder + '/'))) throw new Error('revision_conflict')
    saveValidationState('memoryDirectories', dirs.filter(dir => dir.folder !== folder))
    return
  }
  await requestJSON('/memory/directories', { method: 'DELETE', body: JSON.stringify({ folder, expectedRevision }) })
}
