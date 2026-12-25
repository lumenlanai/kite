import { defineStore } from 'pinia'
import { computed, ref, shallowReactive } from 'vue'
import { botsApi, type BotDeletePreview, type BotFollowUp, type BotInput, type BotOptions, type TimezoneSaved } from '../api/bots'
import { botTimeZone } from '../components/bots/botTime'
import { t } from '../i18n'
import { toast } from '../composables/useToast'
import { useFleetStore } from './fleet'
import { clientTimeZone } from '../util/timezone'
import type { BotEvent, BotRunView, BotView } from '../wire/events'

// 自动化：服务端那份是唯一的真相，这里只缓存最近收到的自动化与运行记录，不在本地推演状态。
//   · bot.event 帧：自动化按 rev 丢弃旧的；运行按运行号并入（新的排前面）。
//   · 打开页面时读一次列表与选项；选中某个自动化时读它的运行记录，滚到底再按游标取下一页。
//   · 动作（试跑 / 暂停 / 继续 / 保存 / 删除 / 接着问）都由服务端处理，成功后以服务端回的视图为准；失败只往外抛，由页面弹一句话。

const RUNS_PAGE = 12

/** 新的在前：先看创建时间，同一时刻按运行号。 */
const newer = (a: BotRunView, b: BotRunView) => Date.parse(b.createdAt) - Date.parse(a.createdAt) || b.runId.localeCompare(a.runId)

function upsertRun(cur: BotRunView[], r: BotRunView): BotRunView[] {
  const rest = cur.filter((x) => x.runId !== r.runId)
  return [...rest, r].sort(newer)
}

export const useBotsStore = defineStore('bots', () => {
  const fleet = useFleetStore()
  const byId = shallowReactive<Record<string, BotView>>({})
  const runsOf = shallowReactive<Record<string, BotRunView[]>>({})
  /** 还有更早的运行记录时，下一页的游标；没有就是 undefined。 */
  const runsNext = shallowReactive<Record<string, string | undefined>>({})
  const runsLoading = shallowReactive<Record<string, boolean>>({})
  const options = ref<BotOptions | null>(null)
  const loaded = ref(false)
  /** 最近一次读选项是否失败，以及是否正在读：弹框与设置页据此给出说明和「重试」。 */
  const optionsFailed = ref(false)
  const optionsLoading = ref(false)
  /** 最近一次读列表是否失败（失败时页面按空态说话，不弹错误）。 */
  const failed = ref(false)

  const list = computed(() => Object.values(byId).sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt) || a.botId.localeCompare(b.botId)))
  const get = (id: string): BotView | undefined => byId[id]
  const runs = (id: string): BotRunView[] => runsOf[id] ?? []
  const runsDone = (id: string): boolean => runsOf[id] !== undefined && runsNext[id] === undefined
  const run = (botId: string, runId: string): BotRunView | undefined => runsOf[botId]?.find((r) => r.runId === runId)
  /** 某条会话是哪次运行留下的（会话页「接着问」据此认回运行）。 */
  const runBySession = (sessionId: string): BotRunView | undefined => {
    for (const rs of Object.values(runsOf)) {
      const hit = rs.find((r) => r.sessionId === sessionId)
      if (hit) return hit
    }
    return undefined
  }

  const machineName = (id: string): string => options.value?.machines.find((m) => m.machineId === id)?.name ?? id
  const agentLabel = (machineId: string, agent: string): string => options.value?.machines.find((m) => m.machineId === machineId)?.agents.find((a) => a.agent === agent)?.label ?? agent
  const groupName = (id?: string): string => options.value?.groups.find((g) => g.groupId === id)?.name ?? ''
  const sessionName = (id?: string): string => (id ? fleet.sessions.find((s) => s.id === id)?.title ?? '' : '')

  function applyBot(v: BotView) {
    const cur = byId[v.botId]
    if (cur && v.rev < cur.rev) return
    byId[v.botId] = v
  }
  function drop(id: string) {
    delete byId[id]
    delete runsOf[id]
    delete runsNext[id]
  }
  function applyRun(r: BotRunView) {
    const cur = runsOf[r.botId]
    if (!cur) return
    // 比已读到的最早一条还早、且后面还有页：留给翻页去取，别插出一个空洞。
    const oldest = cur[cur.length - 1]
    if (oldest && runsNext[r.botId] !== undefined && newer(r, oldest) > 0 && !cur.some((x) => x.runId === r.runId)) return
    runsOf[r.botId] = upsertRun(cur, r)
  }

  /** 收到一帧 bot.event。 */
  function applyEvent(ev: BotEvent) {
    if (ev.kind === 'bot.deleted') return drop(ev.botId)
    // 服务端这次没拼出完整的一份：自己去读，不停在旧状态
    if (ev.kind === 'bot.changed') return ev.bot ? applyBot(ev.bot) : void refreshOne(ev.botId)
    if (ev.kind === 'run.changed' && ev.run) {
      applyRun(ev.run)
      if (ev.bot) applyBot(ev.bot)
      else if (!byId[ev.botId]) void refreshOne(ev.botId)
    }
  }
  async function refreshOne(id: string) {
    try {
      applyBot(await botsApi.get(id))
    } catch {
      // 读不到就等下一帧或下一次打开
    }
  }

  // 服务端没收下这台设备的时区（会挪动已开启的自动）：这次打开期间不再报，由用户在弹框里自己改。
  let zoneDeclined = false
  /** 账号没设过时区：没有已开启的定时自动才静默记下这台设备的时区；有就不动（否则它们会悄悄挪时间），由弹框提示用户自己改。 */
  async function recordDeviceZone(o: BotOptions) {
    if (zoneDeclined) return
    try {
      const all = await botsApi.list()
      if (all.some((x) => x.state === 'enabled' && x.triggers.some((tr) => tr.kind !== 'event'))) return
      const { tz } = await botsApi.setTimezone(clientTimeZone())
      if (!tz) {
        zoneDeclined = true
        return
      }
      o.timezone = tz
      o.timezoneSet = true
    } catch {
      // 没记下就保持原样，下次打开再试
    }
  }
  /** 用户自己改时区；重新安排后的自动由 bot.event 推来。 */
  async function changeTimezone(tz: string): Promise<TimezoneSaved> {
    const saved = await botsApi.setTimezone(tz, 'user')
    botTimeZone.value = saved.tz || tz
    if (options.value) options.value = { ...options.value, timezone: botTimeZone.value, timezoneSet: true }
    return saved
  }
  async function loadOptions() {
    if (optionsLoading.value) return
    optionsLoading.value = true
    try {
      const next = await botsApi.options()
      // 时区没读到：给的只是占位值，不据此判断设过没有，也不上报这台设备的时区、不提示不一致。
      const zoneUnread = !!next.unavailable?.includes('timezone')
      if (zoneUnread) next.timezoneSet = undefined
      else if (next.timezoneSet === false) await recordDeviceZone(next)
      options.value = next
      optionsFailed.value = false
      botTimeZone.value = next.timezone
      // 旧服务端说不出设过没有：时区为空才静默上报浏览器时区（服务端只在未设置时生效）。
      if (!zoneUnread && next.timezoneSet === undefined && !next.timezone) void botsApi.setTimezone(clientTimeZone()).catch(() => undefined)
      // 读到了、但服务端说有一部分没读全：同样提醒一句。
      if (next.unavailable?.length) toast(t('automations.optionsFailed'), 6000, 'warn')
    } catch {
      // 选项读不到：保留上一次读到的结果；电脑与智能体取实时机群。提醒用浮层，不占位。
      optionsFailed.value = true
      toast(t('automations.optionsFailed'), 6000, 'warn')
    } finally {
      optionsLoading.value = false
    }
  }
  async function load() {
    try {
      const all = await botsApi.list()
      const keep = new Set(all.map((b) => b.botId))
      for (const id of Object.keys(byId)) if (!keep.has(id)) drop(id)
      for (const b of all) applyBot(b)
      failed.value = false
    } catch {
      failed.value = true
    }
    loaded.value = true
  }

  /** 读一个自动化的运行记录：more=false 从头读（并入已有的），more=true 往后翻一页。同一时刻同一个自动化只有一个请求在途。 */
  async function loadRuns(id: string, more = false) {
    if (runsLoading[id]) return
    if (more && (runsOf[id] === undefined || runsNext[id] === undefined)) return
    runsLoading[id] = true
    try {
      const page = await botsApi.runs(id, { before: more ? runsNext[id] : undefined, limit: RUNS_PAGE })
      let cur = runsOf[id] ?? []
      for (const r of page.runs) cur = upsertRun(cur, r)
      runsOf[id] = cur
      if (more || runsNext[id] === undefined) runsNext[id] = page.next
    } finally {
      runsLoading[id] = false
    }
  }

  /** 断线重连之后：整份列表和已经读过的运行记录重新读一次（断线期间漏掉的帧靠它补齐）。 */
  function resync() {
    if (!loaded.value) return
    void load()
    for (const id of Object.keys(runsOf)) void loadRuns(id)
  }

  async function create(input: BotInput, tryAfter: boolean): Promise<BotView> {
    const bot = await botsApi.create(input)
    applyBot(bot)
    if (tryAfter) await tryRun(bot.botId).catch(() => undefined)
    return byId[bot.botId] ?? bot
  }
  /** rev 取表单打开时那一版：别处在这之后改过就按冲突处理，不拿最新版去覆盖。 */
  async function update(id: string, input: BotInput, rev?: number): Promise<BotView> {
    const cur = byId[id]
    try {
      const bot = await botsApi.update(id, rev ?? cur?.rev ?? 0, input)
      applyBot(bot)
      return bot
    } catch (e) {
      // 别处刚改过：读回最新的，让用户在最新的上再改一次。
      await refreshOne(id)
      throw e
    }
  }
  async function pause(id: string) {
    applyBot(await botsApi.pause(id))
  }
  async function resume(id: string) {
    applyBot(await botsApi.resume(id))
  }
  async function tryRun(id: string): Promise<BotRunView> {
    const r = await botsApi.tryRun(id)
    applyRun(r)
    await refreshOne(id)
    return r
  }
  const previewDelete = (id: string): Promise<BotDeletePreview> => botsApi.previewDelete(id)
  async function confirmDelete(id: string, token: string) {
    await botsApi.confirmDelete(id, token)
    drop(id)
  }
  async function followUp(botId: string, runId: string): Promise<BotFollowUp> {
    const r = await botsApi.followUp(botId, runId)
    // 接着问开出的会话写回这次运行（服务端的 run.changed 帧也会带来同一份）；会话号与这次运行的相同 = 接回了原会话。
    const cur = run(botId, runId)
    if (cur) applyRun({ ...cur, followUpSessionId: r.sessionId })
    return { sessionId: r.sessionId, resumed: !!cur?.sessionId && cur.sessionId === r.sessionId }
  }

  return { byId, list, get, runs, runsDone, runsLoading, run, runBySession, options, optionsFailed, optionsLoading, loaded, failed, machineName, agentLabel, groupName, sessionName, applyEvent, resync, load, loadOptions, changeTimezone, loadRuns, create, update, pause, resume, tryRun, previewDelete, confirmDelete, followUp }
})
