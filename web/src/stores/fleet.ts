import { defineStore } from 'pinia'

// 会话排序（桌面 tab 栏 / 移动切换 sheet 共用一处，防口径漂移）：running 优先 → 最新在前 → id 定序。
// 末级 id tie-break 必须有：比较器 tie 时若不返回 0（旧实现相等也返 -1，compare(a,b)==compare(b,a) 不一致），
// 相同 updatedAt 的行在快照替换后可能互换位置——sheet 开着时行序跳动，点「关闭/删除」会落到错的会话上。
function compareSessions(
  a: { running: boolean; updatedAt: string; id: string },
  b: { running: boolean; updatedAt: string; id: string },
): number {
  if (a.running !== b.running) return a.running ? -1 : 1
  if (a.updatedAt !== b.updatedAt) return a.updatedAt < b.updatedAt ? 1 : -1
  return a.id < b.id ? -1 : a.id > b.id ? 1 : 0
}
import { computed, ref, watch } from 'vue'
import type { FleetAgents, FleetDelta, FleetMachineAgents, FleetSnapshot, Machine, Session } from '../wire/view'
import { SESSION_PURPOSE_AUTOMATION } from '../wire/events'
import { setFleetAgentDisplays } from '../util/agentDisplay'
import { getSessionsByIds, listSessionsPage } from '../api/sessionList'

/** 查过确实没有（不存在或无权看）的会话编号，这段时间内不再重复去问。 */
const MISSING_SESSION_TTL_MS = 30_000

// 机器内 agent 展示顺序的单一口径：owner 保存的 agentOrder 优先，其余新出现/旧 relay 未排序的
// agent 保持 daemon 上报的稳定相对顺序。机群树与所有 agent 选择器必须共用，避免同一台机器两套顺序。
export function orderMachineAgents(machine: Machine): Machine['agents'] {
  const preferred = machine.agentOrder ?? []
  const rank = new Map(preferred.map((name, index) => [name, index]))
  return machine.agents
    .map((agent, index) => ({ agent, index }))
    .sort((a, b) => (rank.get(a.agent.name) ?? preferred.length + a.index) - (rank.get(b.agent.name) ?? preferred.length + b.index))
    .map(({ agent }) => agent)
}

// 同名机重复条目分组（MI-W 起不再隐藏）：同一台机重复接入会生成不同 machine id →
// 机群里出现重复条目（如同一台 buzz 两条：一条「在线 0s」、一条「离线 4m」，同 hostname / 版本）。
// relay 侧 enroll 去重风险高（误把真异机当同台），web 侧只做**保守**判断：
//   规则——「hostname 与某台在线机相同的离线机」判为「可能是被替换的旧电脑」（replaced）。
// 两台都在线 / 都离线 → 都留在 kept（不误伤真实异机同名，也不武断挑一条）。
// hostname 缺失（旧 daemon 未报）的机器不参与判断，原样留在 kept（无可靠合并键）。
// 以前 replaced 直接被藏起来，用户永远看不到、也就没法移除或合并；现在单独成组交给设备页展示。
// kept 与旧的去重结果一致——名额 / 用量计数以 kept 为准，规则不变。纯函数、不改入参，便于单测。
function partitionMachines(list: Machine[]): { kept: Machine[]; replaced: Machine[] } {
  const onlineHosts = new Set<string>()
  for (const m of list) {
    if (m.online && m.hostname) onlineHosts.add(m.hostname)
  }
  const kept: Machine[] = []
  const replaced: Machine[] = []
  for (const m of list) {
    if (!m.online && m.hostname && onlineHosts.has(m.hostname)) replaced.push(m)
    else kept.push(m)
  }
  return { kept, replaced }
}

// 机群状态：机器在线态 + agent 能力 + 会话清单 + 长空状态统计。
// 选择粒度下沉到 selectedSessionId（一个 agent 可并发多会话，不能只到 (machine,agent)）。
export const useFleetStore = defineStore('fleet', () => {
  const machines = ref<Machine[]>([])
  const agentCache = new Map<string, FleetMachineAgents>()
  let baseMachines: Machine[] = []
  let warnedMissingAgentCache = false
  // 快照里每台电脑带来的智能体显示名登记出去（密钥界面等处按名叫这家智能体）；同步登记，直接改 machines 也算。
  watch(machines, (ms) => setFleetAgentDisplays(ms.flatMap((m) => m.supportedAgents ?? [])), { immediate: true, flush: 'sync' })
  const sessions = ref<Session[]>([])
  const online = ref(0)
  const running = ref(0)
  // 已收到过至少一帧权威 fleet 快照：区分「机群真是空的」与「还没同步到」。
  // 接入弹框据此锚定入册事件基线（快照前打开的弹框不把首帧全量误判成新机）。
  const synced = ref(false)

  // 当前选中的机器 / agent（驱动左栏高亮）+ 显式选中的会话（驱动会话视图取流）。
  const selectedMachine = ref<string | null>(null)
  const selectedAgent = ref<string | null>(null)
  const selectedSessionId = ref<string | null>(null)
  let awaitingSessionId: string | null = null

  // 厂商筛选（Topbar「全部厂商▾」pill 写入）：null=全部；按 agent.vendor 过滤展示列表。
  // 注意：只过滤"展示用"的机群/会话列表，不动 selectedSessionId / currentSession 选择模型。
  const vendorFilter = ref<string | null>(null)

  // 机群里出现过的全部 vendor（去重、稳定排序），供 pill 下拉列项。
  const vendorOptions = computed<string[]>(() => {
    const set = new Set<string>()
    for (const m of machines.value) for (const a of m.agents) if (a.vendor) set.add(a.vendor)
    return [...set].sort()
  })

  // 去重后的机群（同名在线机的离线重复条归入 replacedMachines）——**不叠加 vendor 筛选**。
  // 「真实机器台数」的单一口径：用量计 / 名额展示（UsageMeters）与机群树都以它为准，避免同一台机重装 /
  // 重连换 machine_id 后遗留的离线僵尸条被重复计数（接入显示 3/2 的根因）。vendor pill 是纯展示
  // 筛选、不改变「用户有几台机」，故名额计数绝不能受它影响——所以在此处（vendor 之前）先去重。
  const partitioned = computed(() => partitionMachines(machines.value))
  const activeMachines = computed<Machine[]>(() => partitioned.value.kept)
  // 「可能是被替换的旧电脑」：同名离线的旧记录 + 重装时已停用的记录。设备页单独成组展示，名额计数不含前者。
  const replacedMachines = computed<Machine[]>(() => [
    ...partitioned.value.replaced,
    ...partitioned.value.kept.filter((m) => m.retired && !m.online),
  ])

  // 按 vendorFilter 过滤后的机群：每台机只保留命中 vendor 的 agent，过滤后无 agent 的机器整台隐藏。
  // filter=null 时原样返回（含无 agent 的机器，保持原展示）。基底已是 activeMachines（去重后），故
  // 树与用量计同源、不再各去各的重。
  // 在线优先排序（[真机反馈 #8]）：在线机置顶、离线机沉底；同在线态内保持原相对顺序（V8 stable sort）。
  function onlineFirst(list: Machine[]): Machine[] {
    return list.slice().sort((a, b) => Number(b.online) - Number(a.online))
  }
  const filteredMachines = computed<Machine[]>(() => {
    const v = vendorFilter.value
    const ordered = activeMachines.value.map((m) => ({ ...m, agents: orderMachineAgents(m) }))
    const base = !v
      ? ordered
      : ordered
          .map((m) => ({ ...m, agents: m.agents.filter((a) => a.vendor === v) }))
          .filter((m) => m.agents.length > 0)
    return onlineFirst(base)
  })

  // 每收到一帧机群更新加一：不看内容的「有动静」信号（relay 每次写行动档案也会通知）。
  const snapshotSeq = ref(0)
  // 只在 fleet.snapshot 帧加一：本账号的机器或会话结构真的变了。心跳（delta）、智能体静态字段（agents）、
  // 无变化帧（same）都不加——行动记录重读只认它，不认 snapshotSeq。
  const structureSeq = ref(0)

  // ── 已结束会话按页取 ──
  // 机群快照只带没结束的会话 + 最近几条已结束的；较早已结束的滚动到底时按页取（loadMoreEnded）。
  // endedTotal=null 表示服务端发的是全量快照（旧版本）：此时「快照里没有」仍等于「已被删除」，不做分页。
  const endedTotal = ref<number | null>(null)
  const endedNext = ref('')
  const endedPaging = ref<'idle' | 'loading' | 'error'>('idle')
  // 一旦自己翻过页，后续游标以自己的为准（快照里的游标永远指向「窗口之后」，翻过之后会回头重取）。
  const pagingStarted = ref(false)
  const hasMoreEnded = computed(() => endedTotal.value !== null && endedNext.value !== '')
  /** 翻到过底：给列表末尾一句「没有更早的会话了」用——一页都没翻过时不说。 */
  const endedExhausted = computed(() => pagingStarted.value && endedNext.value === '')

  function resetAgentCache() {
    agentCache.clear()
    // Wait for this connection's base snapshot before changing the displayed machines.
    baseMachines = []
  }

  function hydrate(machine: Machine): Machine {
    const cached = agentCache.get(machine.id)
    if (!cached) {
      if (!warnedMissingAgentCache) {
        warnedMissingAgentCache = true
        console.warn('Missing fleet agent cache for machine', machine.id)
      }
      return machine
    }
    const seen = new Set<string>()
    const agents = machine.agents.map((agent) => {
      if (seen.has(agent.name)) return agent
      seen.add(agent.name)
      const fields = cached.agentCaps[agent.name]
      if (!fields) return agent
      const hydrated = { ...agent }
      if (hydrated.caps === undefined && fields.caps !== undefined) hydrated.caps = fields.caps
      if (hydrated.conversation === undefined && fields.conversation !== undefined) hydrated.conversation = fields.conversation
      if (hydrated.sandbox === undefined && fields.sandbox !== undefined) hydrated.sandbox = fields.sandbox
      return hydrated
    })
    const hydrated = { ...machine, agents }
    if (cached.supportedAgents === null) delete hydrated.supportedAgents
    else hydrated.supportedAgents = cached.supportedAgents
    return hydrated
  }

  function applyAgents(frame: FleetAgents) {
    for (const entry of frame.machines) agentCache.set(entry.id, entry)
    if (baseMachines.length) machines.value = baseMachines.map(hydrate)
    snapshotSeq.value++
  }

  function applyDelta(frame: FleetDelta) {
    const patches = new Map(frame.machines.map((entry) => [entry.id, entry]))
    baseMachines = baseMachines.map((machine) => {
      const patch = patches.get(machine.id)
      if (!patch) return machine
      const next = { ...machine }
      if (patch.lastSeen === null) delete next.lastSeen
      else next.lastSeen = patch.lastSeen
      if (patch.metrics === null) delete next.metrics
      else next.metrics = patch.metrics
      return next
    })
    machines.value = baseMachines.map(hydrate)
    snapshotSeq.value++
  }

  function markSame() {
    snapshotSeq.value++
  }

  function applySnapshot(s: FleetSnapshot) {
    synced.value = true
    snapshotSeq.value++
    structureSeq.value++
    // agents 一律兜底为数组：relay 对刚接入、agent 扫描尚未完成的机器可能下发 agents:null（Go nil slice
    // 序列化成 null），而 wire 契约里 agents 为非空数组，全前端 m.agents.length / m.agents[0] 直接读——
    // 一台机 agents 为 null 就在 dispatch 内抛错、整帧快照 apply 失败 → 白屏（「新增主机后样式全崩」根因，
    // 在唯一权威摄入口兜底，下游各读点（vendorOptions / filteredMachines / FleetView agentCount /
    // MachineTree）无需再逐处防护。relay 侧亦已修不再下发 null（cloneMachine），此处为契约兜底、双保险。
    const incomingMachines = (s.machines ?? []).map((m) => (m.agents ? m : { ...m, agents: [] }))
    if (s.agentsSplit === true) {
      baseMachines = incomingMachines
      const visible = new Set(baseMachines.map((machine) => machine.id))
      for (const id of agentCache.keys()) {
        if (!visible.has(id)) agentCache.delete(id)
      }
      machines.value = baseMachines.map(hydrate)
    } else {
      resetAgentCache()
      machines.value = incomingMachines
    }
    const incoming = s.sessions ?? []
    if (typeof s.endedTotal === 'number') {
      // 瘦身快照：已经加载过的已结束会话（翻页取来的、按编号补取的、刚被新结束的会话挤出窗口的）继续留着，
      // 快照里同编号的行更新鲜、以快照为准；被删除靠 session.removed 帧明说，不再靠「快照里没有」推断。
      const present = new Set(incoming.map((x) => x.id))
      const kept = sessions.value.filter((x) => !present.has(x.id) && !!x.endedAt)
      sessions.value = kept.length ? [...incoming, ...kept] : incoming
      endedTotal.value = s.endedTotal
      if (!pagingStarted.value) endedNext.value = s.endedNext ?? ''
    } else {
      sessions.value = incoming
      endedTotal.value = null
      endedNext.value = ''
      pagingStarted.value = false
    }
    online.value = s.online ?? 0
    running.value = s.running ?? 0
    // 首次有数据时默认选中第一台在线机的第一个 agent。
    if (!selectedMachine.value && machines.value.length) {
      const m = machines.value.find((x) => x.online) ?? machines.value[0]
      selectedMachine.value = m.id
      selectedAgent.value = m.agents[0]?.name ?? null
    }
    if (awaitingSessionId && sessions.value.some((x) => x.id === awaitingSessionId)) awaitingSessionId = null
    // Pin the initial visible session; background activity must not navigate.
    if (!selectedSessionId.value) selectedSessionId.value = latestForSelection()?.id ?? null
    // 若所选会话已不在快照里，回落到当前 (machine,agent) 的最新会话。
    if (!awaitingSessionId && selectedSessionId.value && !sessions.value.some((x) => x.id === selectedSessionId.value)) {
      selectedSessionId.value = latestForSelection()?.id ?? null
    }
  }

  // 选中一台机器（可带 agent）；会话选中回落到该 (machine,agent) 的最新会话。
  function select(machineId: string, agent?: string) {
    awaitingSessionId = null
    selectedMachine.value = machineId
    if (agent) selectedAgent.value = agent
    else {
      const m = machines.value.find((x) => x.id === machineId)
      selectedAgent.value = m?.agents[0]?.name ?? null
    }
    selectedSessionId.value = latestForSelection()?.id ?? null
  }

  // 选中 (machine, agent) 上下文但**不钉死**具体会话（selectedSessionId=null）：currentSession 回落到
  // 该上下文「running 优先、最新」的会话。用于「刚起一条新会话」后让视图跟踪到那条新起的——
  // 直接 select() 会把 selectedSessionId 钉到「最新的**已存在**会话」（如旧的已结束 shell），
  // 新会话经快照到达后反而切不过去（[自测 2026-06-20 发现的 shell 终端起后选中旧会话 bug]）。
  function trackLatest(machineId: string, agent: string) {
    awaitingSessionId = null
    selectedMachine.value = machineId
    selectedAgent.value = agent
    selectedSessionId.value = null
  }

  // Explicit start receipt may precede the fleet snapshot. Keep its exact target.
  // 新开的会话（trackSession 登记过的）：早到的一次查询没查到不等于不存在，30 秒的「不存在」缓存对它们不生效。
  const trackedIds = new Set<string>()
  function trackSession(machineId: string, agent: string, sessionId: string) {
    trackedIds.add(sessionId)
    awaitingSessionId = sessionId
    selectedMachine.value = machineId
    selectedAgent.value = agent
    selectedSessionId.value = sessionId
  }

  // hasSession：该会话是否在当前 fleet 快照里（跳会话页前的存在性守门，避免落到无关会话/空态，见 BUG-04）。
  function hasSession(sessionId: string | null | undefined): boolean {
    return !!sessionId && sessions.value.some((x) => x.id === sessionId)
  }

  // 显式选中某个会话（会话 tab / 机群树里点具体 session）；同步高亮其 machine/agent。
  function selectSession(sessionId: string) {
    awaitingSessionId = null
    const s = sessions.value.find((x) => x.id === sessionId)
    if (!s) return
    selectedMachine.value = s.machineId
    selectedAgent.value = s.agent
    selectedSessionId.value = sessionId
  }

  // 清空会话选中（关掉最后一个可见 tab 后用，[Bug 修：tab 关闭后机群树仍高亮已隐藏会话]）：只清
  // selectedSessionId（**保留** machine/agent 上下文，tab 栏「＋新终端」仍在该上下文）。机群树叶子高亮以
  // selectedSessionId 为据（MachineTree :class sel=selectedSessionId===s.id），清掉它高亮即消失；主区据
  // 会话页的 hidden-aware current 回落空态，二者一致。
  function clearSession() {
    awaitingSessionId = null
    selectedSessionId.value = null
  }

  // 某机某 agent 的会话（活动在前，按更新时间倒序）——会话 tab 栏 / 机群树用。
  function sessionsOf(machineId: string | null, agent: string | null): Session[] {
    if (!machineId) return []
    return sessions.value
      .filter((s) => s.machineId === machineId)
      .filter((s) => !agent || s.agent === agent)
      // 自动化每次运行留下的会话不进普通会话列表，只从运行详情进（按编号找仍找得到，只读打开）。
      .filter((s) => s.purpose !== SESSION_PURPOSE_AUTOMATION)
      .slice()
      .sort(compareSessions)
  }

  // mock：插入 / 更新一个会话（startSession 演示用）。
  function upsertSession(s: Session) {
    const i = sessions.value.findIndex((x) => x.id === s.id)
    if (i >= 0) sessions.value[i] = s
    else sessions.value = [s, ...sessions.value]
  }

  // 滚动到底：取下一页更早的已结束会话。取失败不清已显示的行，状态落 error 由列表尾的「重试」再来。
  async function loadMoreEnded() {
    if (endedPaging.value === 'loading' || !hasMoreEnded.value) return
    endedPaging.value = 'loading'
    try {
      const page = await listSessionsPage({ state: 'ended', after: endedNext.value })
      const have = new Set(sessions.value.map((x) => x.id))
      const fresh = page.items.filter((x) => !have.has(x.id))
      if (fresh.length) sessions.value = [...sessions.value, ...fresh]
      pagingStarted.value = true
      endedNext.value = page.next
      endedTotal.value = page.total
      endedPaging.value = 'idle'
    } catch {
      endedPaging.value = 'error'
    }
  }

  // 按编号补取不在已加载里的会话（深链 / 通知 / 行动页点进一个很久以前结束的会话）。
  // 同一个短窗口里来的编号合成一次请求（一屏卡片各要各的会话也只发一次）；
  // 查不到的（不存在或无权看）记一笔，这段时间不重复去问；取失败会抛出，由调用方决定怎么提示。
  const missingAt = new Map<string, number>()
  const inflight = new Map<string, Promise<void>>()
  let batchIds = new Set<string>()
  let batchPromise: Promise<void> | null = null
  async function fetchBatch(ids: string[]) {
    try {
      const got = await getSessionsByIds(ids)
      const have = new Set(sessions.value.map((x) => x.id))
      const fresh = got.filter((x) => !have.has(x.id))
      if (fresh.length) sessions.value = [...sessions.value, ...fresh]
      const found = new Set(got.map((x) => x.id))
      for (const id of ids) if (!found.has(id)) missingAt.set(id, Date.now())
    } finally {
      for (const id of ids) inflight.delete(id)
    }
  }
  function enqueueFetch(ids: string[]): Promise<void> {
    for (const id of ids) batchIds.add(id)
    if (!batchPromise) {
      batchPromise = new Promise<void>((resolve, reject) => {
        setTimeout(() => {
          const list = [...batchIds]
          batchIds = new Set()
          batchPromise = null
          fetchBatch(list).then(resolve, reject)
        }, 16)
      })
    }
    return batchPromise
  }
  function ensureSessions(ids: Array<string | null | undefined>): Promise<void> {
    const now = Date.now()
    const wanted = [...new Set(ids.filter((id): id is string => !!id))]
    const waits: Promise<void>[] = []
    const need: string[] = []
    for (const id of wanted) {
      if (sessions.value.some((x) => x.id === id)) continue
      const pending = inflight.get(id)
      if (pending) { waits.push(pending); continue }
      const missed = missingAt.get(id)
      if (missed !== undefined && now - missed < MISSING_SESSION_TTL_MS && !trackedIds.has(id)) continue
      need.push(id)
    }
    if (need.length) {
      const p = enqueueFetch(need)
      for (const id of need) inflight.set(id, p)
      waits.push(p)
    }
    return Promise.all(waits).then(() => undefined)
  }
  /** 取一个会话：已加载的直接给，否则按编号补取；查不到返回 null。 */
  async function resolveSession(sessionId: string | null | undefined): Promise<Session | null> {
    if (!sessionId) return null
    await ensureSessions([sessionId])
    return sessions.value.find((x) => x.id === sessionId) ?? null
  }

  // 本地移除一个会话（删会话乐观更新 + mock killSession 演示复用）。
  // 删除后 relay 推回的 fleet.snapshot 是权威，这里只为即时反馈；选中被删则回落到最近会话。
  function removeSession(sessionId: string) {
    // 判「删的是否是正在看的会话」要按 currentSession（而非 selectedSessionId）：经 trackLatest 起的会话
    // selectedSessionId=null、currentSession 靠回落算出——只看 selectedSessionId 会漏掉这种、删后掉空态
    // （自测 2026-06-20-4 实见：删 trackLatest 起的 shell 后没回落到 claude）。
    const wasCurrent = currentSession.value?.id === sessionId
    const gone = sessions.value.find((x) => x.id === sessionId)
    if (gone?.endedAt && endedTotal.value !== null && endedTotal.value > 0) endedTotal.value--
    sessions.value = sessions.value.filter((x) => x.id !== sessionId)
    if (selectedSessionId.value === sessionId) selectedSessionId.value = null
    if (!wasCurrent) return
    // 先在当前 (machine,agent) 上下文回落。
    const inContext = latestForSelection()
    if (inContext) {
      selectedSessionId.value = inContext.id
      return
    }
    // 当前上下文已空（如删掉机器上唯一的 shell）→ 回落到同机其它会话（running 优先、最新）并同步 agent。
    // 否则视图 `v-if="current"` 整片塌成空状态，哪怕同机还有在跑的会话 / 栅格里还钉着别的终端。
    const fallback = sessionsOf(selectedMachine.value, null)[0] ?? null
    if (fallback) {
      selectedAgent.value = fallback.agent
      selectedSessionId.value = fallback.id
    } else {
      selectedSessionId.value = null
    }
  }

  // 当前 (machine,agent) 下默认会话（无显式选中时的回落）。
  function latestForSelection(): Session | null {
    return sessionsOf(selectedMachine.value, selectedAgent.value)[0] ?? null
  }

  // 当前会话：优先显式选中的 session；否则取 (machine,agent) 的最新会话。
  const currentSession = computed<Session | null>(() => {
    if (selectedSessionId.value) {
      const s = sessions.value.find((x) => x.id === selectedSessionId.value)
      if (s) return s
    }
    return latestForSelection()
  })

  // 当前 (machine,agent) 下的会话清单（会话 tab 栏）。
  const currentSessions = computed<Session[]>(() =>
    sessionsOf(selectedMachine.value, selectedAgent.value),
  )

  // 机器显示名：优先用户改的 displayName，其次 daemon 上报的 hostname，回落到 machine id。
  // 机群树 / 卡片有完整 Machine 对象可直接同款回退；会话视图只持有 machineId，走此查表。
  function machineLabel(id: string | null | undefined): string {
    if (!id) return ''
    const m = machines.value.find((x) => x.id === id)
    return m?.displayName || m?.hostname || id
  }

  return {
    machines,
    sessions,
    online,
    running,
    synced,
    selectedMachine,
    selectedAgent,
    selectedSessionId,
    vendorFilter,
    vendorOptions,
    activeMachines,
    replacedMachines,
    filteredMachines,
    applySnapshot,
    applyAgents,
    applyDelta,
    markSame,
    resetAgentCache,
    snapshotSeq,
    structureSeq,
    endedTotal,
    endedPaging,
    hasMoreEnded,
    endedExhausted,
    loadMoreEnded,
    ensureSessions,
    resolveSession,
    select,
    trackLatest,
    trackSession,
    hasSession,
    selectSession,
    clearSession,
    sessionsOf,
    upsertSession,
    removeSession,
    currentSession,
    currentSessions,
    machineLabel,
  }
})
