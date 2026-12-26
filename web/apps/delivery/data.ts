// 把四个来源读到的事实拼成界面要的样子。这里只拼、不下结论：是哪一步由 facts.ts 判定，什么时候取由 poll.ts 决定。
import { computed, onBeforeUnmount, ref, watch, type Ref } from 'vue'
import { toast, type KiteApp } from '../../packages/kite-app-ui/src'
import { currentRound, judge, lastRound, pending, pickVersion, type Candidate, type Facts, type Round } from './facts'
import { both, lt, t } from './i18n'
import { compare } from './journey'
import { usePoll, type Want } from './poll'
import * as flicker from './sources/flicker'
import * as github from './sources/github'
import * as kite from './sources/kite'
import * as robin from './sources/robin'
import { dayOf, stamp } from './texts'
import { STEPS } from './steps'
import { ended } from './work'
import type { DeliveryAct, DeliveryChoices, DeliveryFix, DeliveryMilestone, DeliveryOpen, DeliveryPlace, DeliveryProduct, DeliveryRound, DeliverySession, DeliveryVersion, OutputLine, ProductForm, SaveDelivery, Source } from './types'

const SEC = 1000, MIN = 60 * SEC
const none = { zh: '', en: '' }
type Setting = kite.ProductSetting

export function useDelivery(app: KiteApp, place: Ref<DeliveryPlace>, go: (p: DeliveryPlace) => void) {
  const picking = ref(false)
  // 运行有更新：一连几次并成一次
  const moved = ref(0)
  let wait: ReturnType<typeof setTimeout> | undefined
  const unwatch = app.onRuns(() => { wait ??= setTimeout(() => { wait = undefined; moved.value++ }, 3 * SEC) })
  onBeforeUnmount(() => { unwatch(); clearTimeout(wait) })
  const poll = usePoll<kite.Why>(wants, (e) => (e instanceof kite.Unread ? e.why : 'failed'), (w) => w === 'sessions' || w === 'files' || w === 'absent')
  const { slots } = poll
  const get = <T>(key: string) => slots[key]?.value as T | undefined

  const setup = computed(() => get<kite.Settings>('settings'))
  const list = computed(() => setup.value?.products ?? [])
  const here = computed(() => list.value.find((p) => p.id === place.value.product) ?? list.value[0])

  // ── 从读到的内容里取事实 ──
  // 键里带着选的是哪个项目、哪个仓库：换了就是另一份内容，旧的不会接着显示
  const robinAt = (p: Setting) => `robin/${p.id}/${p.robinProjectId}`, flickerAt = (p: Setting) => `flicker/${p.id}/${p.flickerProject}`
  const githubAt = (p: Setting) => `github/${p.id}/${[p.repo, p.releasePattern, p.candidatePattern, p.branchPattern].join('|')}`
  const K = { ms: (p: Setting) => `${robinAt(p)}/list`, one: (p: Setting, id: string) => `${robinAt(p)}/one/${id}`, rec: (p: Setting, id: string) => `${robinAt(p)}/recorded/${id}`, fixed: (p: Setting, round: string) => `${robinAt(p)}/repaired/${round}`,
    acc: (p: Setting) => `${flickerAt(p)}/now`, round: (p: Setting, id: string) => `${flickerAt(p)}/round/${id}`, plan: (p: Setting) => `${flickerAt(p)}/plan`, rounds: (p: Setting) => `${flickerAt(p)}/rounds`,
    tags: (p: Setting) => `${githubAt(p)}/tags`, rel: (p: Setting) => `${githubAt(p)}/releases`, old: (p: Setting) => `${githubAt(p)}/history`, pulls: (p: Setting, v: string) => `${githubAt(p)}/pulls/${v}`, packs: (p: Setting, tag: string) => `${githubAt(p)}/packages/${tag}`,
    work: (id: string) => `kite/${id}/work`, sess: (id: string) => `kite/${id}/sessions`, links: (id: string) => `kite/${id}/links`, covers: (id: string) => `kite/${id}/covers`, reports: (id: string, r: string) => `kite/${id}/reports/${r}`, env: (p: Setting) => `kite/${p.id}/environments`, files: (id: string, dir: string) => `kite/${id}/files/${dir}`, out: (s: string) => `kite/output/${s}` }
  const milestones = (p: Setting) => get<robin.Milestone[]>(K.ms(p))
  const milestoneOf = (p: Setting, v: string) => milestones(p)?.find((m) => m.version === v && m.status !== 'abandoned')
  /** 最近一页随时更新，更早的只在需要时读：两份合起来，同一个标签以最近一页为准 */
  const releases = (p: Setting) => [...new Map([...get<github.Release[]>(K.old(p)) ?? [], ...get<github.Release[]>(K.rel(p)) ?? []].map((r) => [r.tag, r])).values()]
  const release = (p: Setting, v: string) => releases(p).find((r) => r.final && r.version === v)
  /** GitHub 没装、没连，或没有写仓库：都是看不到代码仓 */
  const noRepo = (p: Setting) => (!p.repo ? true : slots[K.tags(p)]?.why === 'absent' || slots[K.rel(p)]?.why === 'absent' ? 'absent' as const : false)
  const acceptanceOf = (p: Setting, v: string) => { const a = get<flicker.Acceptance>(K.acc(p)); return a?.version === v ? a : undefined }
  const candidatePattern = (p: Setting) => p.candidatePattern || 'v*-rc*'

  /** 用户填的优先；没填时用「发布」里开着的那一个 */
  const environmentOf = (p: Setting, v: string) => p.environmentUrl || setup.value?.rounds[`${p.id}:${v}`]?.environmentUrl
  /** 候选：标签里序号最大的，和用户填的，取更新的一个；是同一个时，用户填的提交和构建更准。 */
  function candidateOf(p: Setting, v: string): Candidate | undefined {
    const tag = github.candidateOf(get<github.Tag[]>(K.tags(p)) ?? [], candidatePattern(p), v), typed = setup.value?.rounds[`${p.id}:${v}`]
    if (!typed?.name || (tag && github.nth(tag.name) > github.nth(typed.name))) return tag
    return { name: typed.name, commit: typed.commit || (tag?.name === typed.name ? tag.commit : undefined), build: typed.build }
  }
  function factsOf(p: Setting, v: string): Facts {
    const m = milestoneOf(p, v), detail = m && get<robin.MilestoneDetail>(K.one(p, m.id)), a = acceptanceOf(p, v), out = release(p, v)
    const last = a?.round ? get<Round>(K.round(p, a.round)) : undefined
    const known = m ? get<robin.Recorded[]>(K.rec(p, m.id)) ?? [] : []
    const all = !!last && !!get<string>(K.fixed(p, last.id))
    return {
      mapped: !!p.robinProjectId && !!p.flickerProject,
      requirements: detail ? detail.requirements.length : m?.total ?? 0, met: detail ? detail.requirements.filter((r) => r.met || r.handoff).length : (m?.met ?? 0) + (m?.handedOff ?? 0),
      tagged: !noRepo(p), candidate: candidateOf(p, v),
      released: out ? { commit: get<github.Tag[]>(K.tags(p))?.find((x) => x.name === out.tag)?.commit } : m?.status === 'closed' ? {} : undefined,
      plan: a?.plan ?? 'none', rounds: last ? [last] : [], fixFirst: setup.value?.rounds[`${p.id}:${v}`]?.fixFirst,
      recorded: last ? last.bad.filter((id) => all || known.some((x) => robin.cites(x.ref, last.id, id))) : [],
      environment: !!environmentOf(p, v), sameSession: !!get<kite.Links>(K.links(`${p.id}:${v}`))?.sameSession,
    }
  }
  const older = (p: Setting): Want => ({ key: K.old(p), gap: 5 * MIN, run: () => github.releases(app, p.repo!, p.releasePattern || 'v*', candidatePattern(p), true) })
  /** 做完了，而最近一页发布记录里没有它：要往前翻，才知道是没发布还是发布得早 */
  const unlisted = (p: Setting, m: robin.Milestone) => { const near = get<github.Release[]>(K.rel(p)); return !!near && !noRepo(p) && m.status === 'closed' && !near.some((r) => r.final && r.version === m.version) }
  /** 判断一版在哪一步要读的内容；读到前面的才知道后面的要不要读。 */
  function basis(p: Setting, v: string): Want[] {
    const m = milestoneOf(p, v), out: Want[] = m && unlisted(p, m) ? [older(p)] : [], a = acceptanceOf(p, v), f = factsOf(p, v), last = lastRound(f)
    if (m) out.push({ key: K.one(p, m.id), gap: f.candidate ? 5 * MIN : 2 * MIN, run: () => robin.milestone(app, p.robinProjectId!, m.id, stamp) })
    if (a?.round) out.push({ key: K.round(p, a.round), gap: f.released || last?.verdict ? 5 * MIN : MIN, run: () => flicker.round(app, p.flickerProject!, a.round!) })
    if (m && last?.verdict === 'failed') out.push({ key: K.rec(p, m.id), gap: 5 * MIN, run: () => robin.recorded(app, p.robinProjectId!, m.id) })
    if (last?.verdict === 'failed' && f.released) out.push({ key: K.fixed(p, last.id), gap: 5 * MIN, run: () => robin.repaired(app, p.robinProjectId!, last.id) })
    // 有轮次时先等它读回来：这一轮算数就用它的条目，不必再读方案
    if (a?.ask && (!a.round || slots[K.round(p, a.round)]) && !currentRound(f) && !f.released) out.push({ key: K.plan(p), gap: 5 * MIN, mark: JSON.stringify(a.ask), run: () => flicker.planned(app, p.flickerProject!, a.ask!) })
    if (f.candidate && !f.released && (f.plan === 'none' || f.plan === 'rejected')) out.push({ key: K.links(`${p.id}:${v}`), gap: 5 * MIN, run: () => kite.links(app, `${p.id}:${v}`) })
    return out
  }
  const first = (p: Setting): Want[] => [
    { key: K.ms(p), gap: 5 * MIN, run: () => robin.milestones(app, p.robinProjectId!) },
    { key: K.acc(p), gap: get<flicker.Acceptance>(K.acc(p))?.plan === 'waiting' ? MIN : 5 * MIN, run: () => flicker.acceptance(app, p.flickerProject!) },
    ...(p.repo ? [
      { key: K.tags(p), gap: 5 * MIN, run: () => github.tags(app, p.repo!) },
      { key: K.rel(p), gap: 5 * MIN, run: () => github.releases(app, p.repo!, p.releasePattern || 'v*', candidatePattern(p), false) },
    ] : []),
  ]
  const settled = (list: Want[]) => list.every((w) => slots[w.key])
  /** 最新的正式版；没有发布记录时看里程碑 */
  const newest = (p: Setting) => {
    const out = releases(p).filter((r) => r.final).map((r) => r.version)
    return (out.length ? out : (milestones(p) ?? []).filter((m) => m.status === 'closed').map((m) => m.version)).sort(compare).pop()
  }
  const mapped = (p: Setting) => !!p.robinProjectId && !!p.flickerProject
  /** 先看哪一版；要读的还没到齐时是 undefined */
  function currentOf(p: Setting): string | undefined {
    if (!settled(first(p))) return undefined
    const out = newest(p)
    let unsettled = false
    if (out && acceptanceOf(p, out)) {
      if (!settled(basis(p, out))) return undefined
      unsettled = ['mismatch', 'reflow'].includes(judge(factsOf(p, out)))
    }
    if (!milestones(p)) return get<flicker.Acceptance>(K.acc(p))?.version || out || ''
    const open = (milestones(p) ?? []).filter((m) => m.open && !release(p, m.version)).map((m) => m.version)
    return pickVersion(open, out, unsettled) || get<flicker.Acceptance>(K.acc(p))?.version || ''
  }
  const current = computed(() => (here.value && mapped(here.value) ? currentOf(here.value) : undefined))
  const viewing = computed(() => (/^v\d+\.\d+\.\d+$/.test(place.value.version) ? place.value.version : current.value))

  // ── 现在要读哪些 ──
  function workWant(p: Setting, v: string): Want {
    const id = `${p.id}:${v}`, page = place.value.page, m = milestoneOf(p, v)?.id
    if (page === 'sessions' || page === 'reqs') return { key: K.sess(id), gap: page === 'sessions' ? 10 * SEC : 30 * SEC, mark: m, run: () => kite.sessions(app, id, m) }
    const n = get<kite.Work>(K.work(id))?.tally
    return { key: K.work(id), gap: n && (n.running || n.waiting) ? 15 * SEC : MIN, run: () => kite.work(app, id) }
  }
  /** 看着别的版本时，产品现在怎样仍按当前这一版说：它的对话照样要读 */
  const currentWork = (p: Setting, v: string): Want => ({ key: K.work(`${p.id}:${v}`), gap: MIN, run: () => kite.work(app, `${p.id}:${v}`) })
  function pageWants(p: Setting, v: string): Want[] {
    const { page, tab, kind, folder, id: on } = place.value, id = `${p.id}:${v}`, m = milestoneOf(p, v), out: Want[] = []
    const repo = !noRepo(p)
    const covers = { key: K.covers(id), gap: MIN, mark: m?.id, run: () => kite.covers(app, id, m?.id) }
    const pulls = { key: K.pulls(p, v), gap: 5 * MIN, run: () => github.pulls(app, p.repo!, p.branchPattern?.replace(/\{version\}|\*/, v.slice(1)) || undefined) }
    const linkWant = { key: K.links(id), gap: 5 * MIN, run: () => kite.links(app, id) }
    if (page === 'sessions' && on) {
      const s = get<kite.Work>(K.sess(id))?.sessions?.find((x) => x.id === on)
      if (s && s.state !== 'unavailable') out.push({ key: K.out(on), gap: s.state === 'running' ? 6 * SEC : Infinity, mark: s.state, run: () => kite.output(app, on) })
    }
    if (page === 'reqs') {
      out.push(covers)
      if (tab === 'fixes' && m) out.push({ key: K.rec(p, m.id), gap: 5 * MIN, run: () => robin.recorded(app, p.robinProjectId!, m.id) })
      if (on) out.push(...(repo ? [pulls] : []), { key: K.reports(id, on), gap: MIN, run: () => kite.reports(app, id, on, m?.id) })
    }
    if (page === 'output') {
      const tag = release(p, v)?.tag ?? candidateOf(p, v)?.name
      const what = kind ?? 'pulls'
      if (what === 'files') {
        const at = get<kite.Links>(K.links(id))
        out.push(linkWant)
        if (at) out.push({ key: K.files(id, folder ?? ''), gap: MIN, mark: at.actions.join(), run: () => kite.files(app, at.actions, folder) })
      } else if (repo && what === 'pulls') out.push(pulls, covers)
      else if (repo && tag && releases(p).some((r) => r.tag === tag)) out.push({ key: K.packs(p, tag), gap: 5 * MIN, run: () => github.packages(app, p.repo!, tag) })
    }
    if (page === 'accept' && (tab === 'history' || on) && acceptanceOf(p, v)) {
      out.push({ key: K.rounds(p), gap: 5 * MIN, run: () => flicker.rounds(app, p.flickerProject!) })
      if (on) out.push({ key: K.round(p, on), gap: 5 * MIN, run: () => flicker.round(app, p.flickerProject!, on) })
    }
    if (page === 'journey') {
      if (repo) out.push(older(p))
      const one = milestones(p)?.find((x) => (x.status === 'abandoned' ? x.id : x.version) === (on ?? v))
      if (one) out.push({ key: K.one(p, one.id), gap: 5 * MIN, run: () => robin.milestone(app, p.robinProjectId!, one.id, stamp) })
    }
    return out
  }
  /** 首页要读的，也是每一页都要的 */
  function core(p: Setting): Want[] {
    if (!mapped(p)) return []
    const out = newest(p), read = first(p)
    if (!settled(read)) return read
    const versions = new Set([out && acceptanceOf(p, out) ? out : '', current.value ?? '', viewing.value ?? ''].filter(Boolean))
    return [...read, ...((milestones(p) ?? []).some((m) => unlisted(p, m)) ? [older(p)] : []), ...[...versions].flatMap((v) => basis(p, v)), ...(viewing.value ? [workWant(p, viewing.value)] : []), ...(current.value && current.value !== viewing.value ? [currentWork(p, current.value)] : [])]
  }
  /** 别的产品只看有几件事要处理，不判断在哪一步 */
  function glance(p: Setting): Want[] {
    if (!mapped(p)) return []
    const v = glanceVersion(p), id = `${p.id}:${v}`
    return [first(p)[0], ...(v ? [{ key: K.work(id), gap: MIN, run: () => kite.work(app, id) }] : [])]
  }
  const glanceVersion = (p: Setting) => pickVersion((milestones(p) ?? []).filter((m) => m.open).map((m) => m.version), newest(p), false)
  function wants(): Want[] {
    const p = here.value, out: Want[] = [{ key: 'settings', gap: MIN, run: () => kite.settings(app) }]
    if (p) {
      const base = core(p)
      out.push(...base, ...(viewing.value ? pageWants(p, viewing.value) : []))
      // 开着的验收环境：进来取一次，之后有更新才取；读不到不影响这一页
      if (mapped(p)) out.push({ key: K.env(p), gap: Infinity, mark: String(moved.value), run: () => kite.environments(app, p.id) })
      // 正在看的到齐了再读别的
      if (settled(base) && (viewing.value || !mapped(p))) for (const x of list.value) if (x.id !== p.id) out.push(...glance(x))
    }
    if (picking.value) out.push({ key: 'choices/robin', gap: Infinity, run: () => robin.projects(app) }, { key: 'choices/flicker', gap: Infinity, run: () => flicker.projects(app) })
    return [...new Map(out.map((w) => [w.key, w])).values()]
  }

  // ── 「发布」里开着的验收环境：地址记到那一版，关闭后清掉；用户填过地址就不写 ──
  let keeping = false, again = false
  async function keep() {
    again = true
    if (keeping) return
    keeping = true
    try {
      while (again) {
        again = false
        const p = here.value, on = p && get<kite.Environment[]>(K.env(p)), now = setup.value
        if (!p || !on || !now || slots[K.env(p)].why) continue
        let stored = now.stored
        for (const [id, { environmentRun: run }] of Object.entries(now.rounds)) if (run && id.startsWith(`${p.id}:`) && !on.some((x) => x.run === run) && await kite.closed(app, run)) stored = await kite.saveEnvironment(app, stored, id, run)
        if (!p.environmentUrl) for (const x of on) if (now.rounds[x.id]?.environmentRun !== x.run || now.rounds[x.id].environmentUrl !== x.url) stored = await kite.saveEnvironment(app, stored, x.id, x.run, x.url)
        if (stored !== now.stored) poll.set('settings', kite.settingsOf(stored))
      }
    } catch { /* 下次有更新再记 */ } finally { keeping = false }
  }
  watch(() => [setup.value?.stored.version, here.value && slots[K.env(here.value)]?.at], () => void keep())

  // ── 拼成界面要的样子 ──
  /** 每个来源读到了没有：一点内容都没有是 true，还有旧内容就写明是什么时候的。 */
  function trouble(keys: string[]) {
    const failed: DeliveryVersion['failed'] = {}, denied: NonNullable<DeliveryVersion['denied']> = {}
    for (const key of keys) {
      const s = slots[key], source = key.split('/')[0] as Source
      if (!s?.why || s.why === 'absent' && source === 'github') continue
      if (s.why === 'sessions' || s.why === 'files') { denied[s.why] = true; continue }
      if (failed[source] !== true) failed[source] = s.value === undefined ? true : failed[source] ?? stamp(s.at)
    }
    return { failed, denied }
  }
  const blank = (version: string): DeliveryVersion => ({ version, step: 'develop', requirements: [], sessions: [], todos: [], pulls: [], packages: [], files: [], items: [], fixes: [], history: [] })

  /** 已经有主的版本号：没放弃的里程碑，和发布过的 */
  const taken = (p: Setting) => [...(milestones(p) ?? []).filter((m) => m.status !== 'abandoned').map((m) => m.version), ...releases(p).filter((r) => r.final).map((r) => r.version)]
  /** 默认的「怎样算修好」：原文太长时截短，整句不超过 500 字 */
  const fixedWhen = (title: DeliveryFix['title']) => both('delivery.fixes.default', { title: [...lt(title)].slice(0, 300).join('').replace(/[。.；;]+$/, '') })

  function versionOf(p: Setting, v: string): DeliveryVersion {
    const id = `${p.id}:${v}`, m = milestoneOf(p, v), detail = m && get<robin.MilestoneDetail>(K.one(p, m.id)), a = acceptanceOf(p, v), shown = v === viewing.value
    const f = factsOf(p, v), step = judge(f), last = lastRound(f), now = f.released ? last : currentRound(f), out = release(p, v), latest = current.value ?? v
    const { page, id: on, folder } = place.value
    const base = [...first(p), ...basis(p, v)], extra = !v ? [] : shown ? [workWant(p, v), ...pageWants(p, v)] : [currentWork(p, v)], /* 一个版本都没有时没有别的可读，不等 */ some = !v || !!(slots[K.work(id)] ?? slots[K.sess(id)])
    // 一个对话的输出读不到，只影响那一处；方案全文只在验收页要看，不影响判断在哪一步
    const { failed, denied } = trouble([...base, ...extra].map((w) => w.key).filter((k) => !k.startsWith('kite/output/') && (k !== K.plan(p) || page === 'accept')))
    const rest = pending(f, last), items = now ? now.items : get<Round['items']>(K.plan(p)) ?? []
    const work = get<kite.Work>(shown && (page === 'sessions' || page === 'reqs') ? K.sess(id) : K.work(id)) ?? get<kite.Work>(K.work(id)) ?? get<kite.Work>(K.sess(id))
    const found = get<kite.Covers>(K.covers(id)), layer = get<kite.Layer>(K.files(id, folder ?? ''))
    const listed = get<github.Pull[]>(K.pulls(p, v))
    const cover = (n: number) => found?.pulls.find((x) => x.number === n && x.repo.toLowerCase() === p.repo?.toLowerCase())?.covers ?? []
    const fresh = rest.map((x): DeliveryFix => { const i = last!.items.find((y) => y.id === x); return { id: x, title: i?.title ?? none, done: fixedWhen(i?.title ?? none), redline: !!i?.redline, status: 'unrecorded' } })
    const text = (r: Round) => (f.candidate && currentRound({ candidate: f.candidate, rounds: [r] }) ? f.candidate.name : get<github.Tag[]>(K.tags(p))?.find((x) => x.commit === r.commit && x.name.startsWith(v))?.name ?? '')
    const patch = robin.nextPatch(v, taken(p))
    return {
      ...blank(v), step, failed, denied, loading: !settled(base) || !some, arriving: !settled(extra), hasMilestone: !!m,
      requirements: (detail?.requirements ?? []).map((r) => { const to = r.handoff && milestones(p)?.find((x) => x.id === detail!.handoffs[r.id]); return to ? { ...r, handoff: { zh: to.version, en: to.version } } : r }),
      daily: detail?.daily, tally: work?.tally, linked: work?.linked, dispatched: found?.dispatched, todos: work?.todos ?? [], todosMore: work?.more,
      sessions: (work?.sessions ?? []).map((s) => { const x = slots[K.out(s.id)]; return x ? { ...s, lines: x.value === undefined ? null : x.value as OutputLine[] } : s }),
      pulls: listed ? listed.map((x) => ({ ...x, covers: cover(x.number) })) : (found?.pulls ?? []).map((x) => ({ id: String(x.number), title: none, state: 'open', at: none, covers: x.covers, url: x.url })),
      packages: get(K.packs(p, out?.tag ?? f.candidate?.name ?? '')) ?? [],
      files: page === 'output' ? layer?.files ?? [] : on ? get(K.reports(id, on)) ?? [] : [], folders: layer?.folders ?? (page === 'output' ? [] : undefined),
      items, fixes: [...fresh, ...(m ? get<robin.Recorded[]>(K.rec(p, m.id)) ?? [] : []).map((x) => x.fix)],
      history: (a ? get<Round[]>(K.rounds(p)) ?? [] : []).map((x): DeliveryRound => {
        const r = get<Round>(K.round(p, x.id))
        return { id: x.id, at: stamp(x.at), version: v, candidate: text(x), total: r ? r.items.length : x.total, passed: r?.items.filter((i) => i.status === 'passed').length, result: r && (r.verdict ?? 'open'), items: r?.items ?? [] }
      }),
      candidate: f.candidate?.name, candidateAt: f.candidate && stamp(releases(p).find((r) => r.tag === f.candidate!.name)?.at),
      releasedAt: out && stamp(out.at), state: m?.status,
      n: step === 'reflow' || step === 'blocked' ? rest.length : step === 'verify' ? now?.left ?? items.length : last?.bad.length, target: step === 'reflow' ? patch : v, nowhere: step === 'confirm' && !a?.page,
      noRecord: !!f.released && !failed.flicker && !last && compare(v, latest) >= 0, noRepo: noRepo(p), superseded: compare(v, latest) < 0,
    }
  }
  function journeyOf(p: Setting): DeliveryProduct['journey'] {
    const s = slots[K.ms(p)], dates = new Map(releases(p).filter((r) => r.final).map((r) => [r.version, dayOf(r.at)]))
    const items = (milestones(p) ?? []).map((m): DeliveryMilestone => ({
      id: m.id, version: m.version, name: m.name, met: m.met, total: m.total, handedOff: m.handedOff, goal: get<robin.MilestoneDetail>(K.one(p, m.id))?.goal,
      status: m.status !== 'abandoned' && dates.has(m.version) ? 'released' : m.status, releasedAt: m.status === 'abandoned' ? undefined : dates.get(m.version),
    }))
    for (const [version, releasedAt] of dates) if (!items.some((m) => m.version === version && m.status !== 'abandoned')) items.push({ id: version, version, status: 'released', releasedAt })
    // 做完的那几版发布过没有还没问到：先不画，免得站上的状态变一次
    const asking = place.value.page === 'journey' && !slots[K.old(p)] && (milestones(p) ?? []).some((m) => unlisted(p, m))
    return { items, loading: mapped(p) && (!s || asking), failed: !!s?.why && s.value === undefined }
  }
  function productOf(p: Setting): DeliveryProduct {
    const mine = p.id === here.value?.id, v = mine ? current.value : glanceVersion(p)
    let versions: DeliveryVersion[]
    if (!mapped(p)) versions = [{ ...blank(''), step: 'setup' }]
    else if (!mine) {
      const w = get<kite.Work>(K.work(`${p.id}:${v}`))
      versions = [{ ...blank(v ?? ''), glance: true, loading: !slots[K.ms(p)] || (!!v && !slots[K.work(`${p.id}:${v}`)]), todos: w?.todos ?? [], todosMore: w?.more, tally: w?.tally }]
    } else if (v === undefined) versions = [{ ...blank(place.value.version), loading: true }]
    else versions = [...new Set([v, viewing.value ?? v])].map((x) => versionOf(p, x))
    return {
      id: p.id, name: { zh: p.name, en: p.name }, milestoneProject: p.robinProjectId ?? '', acceptanceProject: p.flickerProject ?? '', repo: p.repo ?? '', branchPattern: p.branchPattern ?? '',
      candidatePattern: p.candidatePattern ?? '', releasePattern: p.releasePattern ?? '', environmentUrl: p.environmentUrl ?? '', versions, journey: journeyOf(p),
    }
  }
  const products = computed(() => list.value.map(productOf))
  const choices = computed<DeliveryChoices>(() => {
    const milestone = get<robin.Project[]>('choices/robin') ?? []
    const repos = [...new Set([...milestone.map((x) => x.repo), ...list.value.map((x) => x.repo)].filter((x): x is string => !!x))]
    return { milestone, acceptance: get<DeliveryChoices['acceptance']>('choices/flicker') ?? [], repo: repos.map((x) => ({ value: x, label: x })) }
  })
  const state = computed(() => (setup.value ? undefined : slots.settings?.why ? 'failed' as const : 'loading' as const))

  // ── 用户点了刷新、点开一处 ──
  async function refresh() {
    if (!(await poll.refresh()) || !Object.values(slots).some((s) => s.why === 'failed')) toast(t('delivery.refreshed'))
  }
  async function open(x: DeliveryOpen) {
    const p = here.value, v = products.value.find((y) => y.id === p?.id)?.versions.find((y) => y.version === viewing.value)
    if (!p || !v) return
    const a = acceptanceOf(p, v.version)
    try {
      switch (x.kind) {
        case 'evidence': return await kite.visit(app, x.url)
        case 'pull': return await kite.visit(app, v.pulls.find((y) => y.id === x.id)?.url)
        case 'package': return await kite.visit(app, v.packages.find((y) => y.id === x.id)?.url)
        case 'round': return await kite.visit(app, flicker.roundPage(p.flickerProject!, x.id))
        case 'item': {
          const round = place.value.page === 'accept' && place.value.id ? place.value.id : currentRound(factsOf(p, v.version))?.id ?? (ended(v) && a?.round)
          return await kite.visit(app, round ? flicker.roundPage(p.flickerProject!, round) : a?.page)
        }
      }
      const req = x.kind === 'newSession' ? v.requirements.find((r) => r.id === x.requirement) : undefined
      const prefill = [t('delivery.start.version', { product: p.name, version: v.version }), req ? t('delivery.start.requirement', { text: lt(req.text) }) : ''].filter(Boolean).join('\n')
      if (await kite.open(app, x, `${p.id}:${v.version}`, v, prefill)) await poll.refresh(true)
    } catch { toast(t('delivery.err.open'), { tone: 'bad' }) }
  }

  // ── 保存和主按钮 ──
  const busy = ref(false)
  /** 写好就关弹框，不等全部重读完；重读完之前按钮先不能点 */
  const reread = () => { busy.value = true; void poll.refresh(true).finally(() => { busy.value = false }) }
  const FIELDS = { name: 'name', milestoneProject: 'robinProjectId', acceptanceProject: 'flickerProject', repo: 'repo', branchPattern: 'branchPattern', candidatePattern: 'candidatePattern', releasePattern: 'releasePattern', environmentUrl: 'environmentUrl' } as const
  /** 只留改过的几项：别处同时改的别的项不受影响 */
  const changed = (now: ProductForm, was?: ProductForm) => Object.fromEntries((Object.keys(FIELDS) as (keyof typeof FIELDS)[]).filter((k) => !was || now[k] !== was[k]).map((k) => [FIELDS[k], now[k]]))

  const save: SaveDelivery = async (x) => {
    const stored = setup.value?.stored, p = here.value, v = viewing.value
    if (!stored || (x.kind !== 'product' && x.kind !== 'remove' && (!p || !v))) return t('delivery.err.save')
    try {
      if (x.kind === 'fixes') return await reflow(p!, v!, x.items)
      if (x.kind === 'remove') {
        poll.set('settings', kite.settingsOf(await kite.removeProduct(app, stored, x.id)))
        toast(t('delivery.toast.removed'))
        go({ product: '', version: '' })
        reread()
        return ''
      }
      if (x.kind === 'product') {
        if (!x.id && list.value.length >= kite.PRODUCTS) return t('delivery.err.products', { n: kite.PRODUCTS })
        poll.set('settings', kite.settingsOf(await kite.saveProduct(app, stored, changed(x.value, x.was), x.id)))
        // 换了里程碑项目，正停在的版本和那一条不一定还有
        if (x.id && x.was && x.value.milestoneProject !== x.was.milestoneProject) go({ product: x.id, version: '' })
      } else if (x.kind === 'environment') await kite.saveProduct(app, stored, { environmentUrl: x.url }, p!.id)
      else await kite.saveRound(app, stored, `${p!.id}:${v}`, { candidate: x.candidate, commit: x.commit })
    } catch (e) { return t(kite.unsaved(e)) }
    toast(t('delivery.toast.saved'))
    reread()
    return ''
  }
  /** 把没通过的条目记到里程碑：发布过的建修复里程碑，没发布的记进当前里程碑。 */
  async function reflow(p: Setting, v: string, texts: { id: string; text: string }[]): ReturnType<SaveDelivery> {
    const f = factsOf(p, v), last = lastRound(f), rest = pending(f, last)
    const fixes = texts.filter((x) => rest.includes(x.id)).map((x) => ({ ...x, title: lt(last?.items.find((i) => i.id === x.id)?.title) || x.id }))
    if (!last || !fixes.length) return ''
    const from = { id: last.id, page: flicker.roundPage(p.flickerProject!, last.id), version: v }
    let kept: robin.Kept
    try {
      kept = f.released ? await robin.draftRepair(app, p.robinProjectId!, from, fixes, releases(p).filter((r) => r.final).map((r) => r.version)) : await robin.draftFixes(app, p.robinProjectId!, from, fixes)
    } catch (e) { kept = { name: v, why: e instanceof kite.Unsaved ? e.text : t(kite.unsaved(e)) } }
    const refused = Object.keys(kept.items ?? {})
    if (!kept.why && !refused.length) toast(t('delivery.toast.fixes', { n: fixes.length, name: kept.name }))
    reread()
    return kept.why || refused.length ? { failed: kept.why ?? t('delivery.err.some', { n: refused.length }), items: kept.items ?? {} } : ''
  }

  const ROLE = ['plan', 'dev', 'accept', 'accept'] as const
  /** 新对话开头的话：用户会看到，点开始之前还能改。 */
  function opening(p: Setting, v: string, act: DeliveryAct): { role: DeliverySession['role']; text: string } {
    const f = factsOf(p, v), last = lastRound(f), now = currentRound(f), who = { product: p.name, version: v }
    const line = (key: 'candidate' | 'accepted' | 'commit' | 'build' | 'environment', x?: string) => (x ? t(`delivery.start.${key}`, { x }) : '')
    const rows = (list: string[]) => list.map((x) => `- ${x}`)
    const say = (role: DeliverySession['role'], ...parts: string[]) => ({ role, text: parts.filter(Boolean).join('\n') })
    if (act === 'writeMilestone') return say('plan', t('delivery.start.plan', who), t('delivery.start.goal'))
    if (act === 'startDev') return say('dev', t('delivery.start.version', who))
    if (act === 'startFix') {
      const m = milestoneOf(p, v), known = (m && get<robin.Recorded[]>(K.rec(p, m.id))) ?? []
      const fixes = (last?.bad ?? []).map((id) => { const kept = known.find((x) => robin.cites(x.ref, last!.id, id))?.fix; return [lt(kept?.title ?? last!.items.find((i) => i.id === id)?.title) || id, lt(kept?.done)].filter(Boolean).join(t('delivery.start.when')) })
      return say('dev', t('delivery.start.fix', who), t('delivery.start.fixes'), ...rows(fixes))
    }
    if (act === 'release') return say('dev', t('delivery.start.release', who), line('accepted', f.candidate?.name), line('commit', now?.commit ?? f.candidate?.commit), t('delivery.start.ask'))
    // 其余都是验收：发布过的验正式版那一份，没发布的验当前候选；开发对话里说过什么一概不带
    const out = f.released && release(p, v), lacking = act === 'supplement' ? now?.items.filter((i) => i.status === 'unknown') ?? [] : []
    return say('accept', t('delivery.start.accept', who), line('candidate', out ? out.tag : f.candidate?.name), line('commit', f.released ? f.released.commit : f.candidate?.commit), line('build', f.released ? undefined : f.candidate?.build), line('environment', environmentOf(p, v)),
      act === 'reaccept' ? t('delivery.start.again') : '', ...(lacking.length ? [t('delivery.start.lacking'), ...rows(lacking.map((i) => lt(i.title)))] : []), t('delivery.start.guide'))
  }
  /** 主按钮按下之后做什么。能打开弹框的由界面自己打开，不到这里。 */
  async function act(x: DeliveryAct) {
    if (x === 'retry') return refresh()
    const p = here.value, v = viewing.value
    if (busy.value || !p || !v) return
    const f = factsOf(p, v), now = currentRound(f), id = `${p.id}:${v}`
    busy.value = true
    try {
      if (x === 'openPlan') return await kite.visit(app, acceptanceOf(p, v)?.page)
      if (x === 'openReview') return await kite.visit(app, now && flicker.roundPage(p.flickerProject!, now.id))
      if (x === 'viewRelease') {
        const out = release(p, v)
        return p.repo && out ? await kite.visit(app, github.releasePage(p.repo, out.tag)) : go({ product: p.id, version: v, page: 'journey' })
      }
      if (x === 'fixFirst') {
        if (!now) return
        try { await kite.saveRound(app, setup.value!.stored, id, { fixFirst: now.id }) } catch (e) { return toast(t(kite.unsaved(e)), { tone: 'bad' }) }
        toast(t('delivery.toast.fixFirst'))
        return void await poll.refresh(true)
      }
      if (x === 'openEnvironment') return void await kite.goRelease(app, p.id, 'environment', f.candidate?.name ?? v)
      if (x === 'release' && await kite.releasedThere(app, p.id)) return void await kite.goRelease(app, p.id, 'release', v)
      let begin = x
      if (x === 'openSession') {
        const role = ROLE[STEPS[judge(f)].phase]
        try {
          const found = await kite.latest(app, id, role, milestoneOf(p, v)?.id)
          if (found) { if (await kite.open(app, { kind: 'session', id: found }, id, { requirements: [], todos: [] }, '')) await poll.refresh(true); return }
        } catch (e) {
          if (!(e instanceof kite.Unread) || e.why !== 'sessions') throw e
          if (await kite.allow(app)) await poll.refresh(true)
          return
        }
        begin = role === 'plan' ? 'writeMilestone' : role === 'dev' ? 'startDev' : 'startAcceptance'
      }
      const { role, text } = opening(p, v, begin)
      if (await kite.start(app, id, role, text)) await poll.refresh(true)
    } catch { toast(t('delivery.err.open'), { tone: 'bad' }) } finally { busy.value = false }
  }
  return { products, choices, state, busy, refresh, open, act, save, pick: () => { picking.value = true } }
}
