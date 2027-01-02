// 资源表按地域分段：每段各有自己的行、页码、总数与状态。没有地域概念的服务就是编号为空的一段。
// 没点「查看其他地域」之前只有默认地域那一段；同一张表的各种读取共用一个轮次号，过期的结果丢弃。
import { computed, ref, type Ref } from 'vue'
import { toast } from '../../packages/kite-app-ui/src'
import { lt, opsList } from './format'
import { t, type MessageKey } from './i18n'
import type { LocalText, OpsKindCount, OpsRegion, OpsResource, OpsResources } from '../../src/wire/events'

interface Segment {
  id: string
  rows: OpsResource[]
  next: string
  total: number
  pages: number
  status: OpsResources['status']
  kinds: OpsKindCount[]
  /** 上一次读取失败：等用户点「重试」，不自动续读。 */
  stuck?: boolean
}
export function toSegment(page: OpsResources, region: OpsRegion | undefined = page.regions?.[0]): Segment {
  const from = region ?? page
  return { id: region?.id ?? '', rows: page.rows ?? [], next: from.next ?? '', total: from.total, pages: 1, status: from.status, kinds: from.kinds ?? [] }
}
export const isBad = (s: Segment) => s.status !== 'ok' && s.status !== 'empty'
/** 没读全：读到了一部分；一样都没读到的是没读到。 */
export const isPartial = (s: Segment) => isBad(s) && (s.rows.length > 0 || s.kinds.some((k) => k.status === 'ok'))
const isLost = (s: Segment) => isBad(s) && !isPartial(s)
const sizeOf = (s: Segment) => s.total || s.rows.length
/** 一段自己的条数：没读到是「—」，没读全带「+」。 */
const segmentCount = (s: Segment) => (isLost(s) ? '—' : isBad(s) ? `${sizeOf(s)}+` : sizeOf(s))

const KINDS = ['server', 'disk', 'snapshot', 'ip', 'security_group', 'vpc']

interface RegionDeps {
  call: <T>(name: string, args: Record<string, unknown>) => Promise<T>
  serviceId: () => string
  kindFilter: Ref<string>
  kindLabel: (kind: string) => string
  /** 查看被收回时收起页面并返回 true。 */
  shut: (e: unknown) => boolean
  /** 默认地域不限种类重读完、且读全了：给它的第一页。 */
  onDefault: (page: OpsResources) => void
}

export function useRegions(d: RegionDeps) {
  const segments = ref<Segment[]>([])
  const others = ref('')
  const left = ref<number>()
  const expanded = ref(false)
  /** 一批全部失败后停下，等用户点「继续查看」。 */
  const halted = ref(false)
  const queued = ref(false)
  const working = ref<'' | 'first' | 'page' | 'regions' | 'rebuild'>('')
  const failed = ref(false)
  const kindOptions = ref<string[]>([])
  const baseKinds = ref<string[]>([])
  const names = ref<Record<string, LocalText>>({})
  /** 表里这些段是按哪个种类读的：游标只能配它用。 */
  let heldKind = ''
  let round = 0
  let seededAt = 0

  const rows = computed(() => segments.value.flatMap((s) => s.rows))
  const regional = computed(() => segments.value.some((s) => s.id))
  const total = computed(() => segments.value.reduce((n, s) => n + sizeOf(s), 0))
  const reading = computed(() => working.value === 'regions' || queued.value)
  const hasMore = computed(() => segments.value.some((s) => s.next && !s.stuck) || (expanded.value && !!others.value && !halted.value))

  // ── 读取 ──
  const nameKey = (id: string, serviceId = d.serviceId()) => `${serviceId}/${id}`
  /** 名称拿到过就留着：之后读失败、返回里没有名称时不被空值盖掉。 */
  function learn(page: OpsResources, kind = d.kindFilter.value) {
    for (const r of page.regions ?? []) if (r.name) names.value[nameKey(r.id)] = r.name
    if (page.kindOptions) kindOptions.value = page.kindOptions
    const kinds = page.regions?.find((r) => r.kinds?.length)?.kinds ?? page.kinds
    // 第一次知道就定下：别的地域读回来时，下拉第一项的字和宽度不变。
    if (!kind && kinds?.length && !baseKinds.value.length) baseKinds.value = kinds.map((k) => k.kind)
  }
  const list = (args: Record<string, unknown>, kind = d.kindFilter.value) => d.call<OpsResources>('kite_list_ops_resources', { serviceId: d.serviceId(), kind, ...args })
  function begin(what: typeof working.value) {
    if (working.value === 'regions') queued.value = true
    working.value = what
    return ++round
  }
  function finish(mine: number) {
    if (mine !== round) return
    working.value = ''
    if (queued.value) void readOthers()
  }
  const replace = (s: Segment) => { segments.value = segments.value.map((x) => (x.id === s.id ? s : x)) }
  const append = (s: Segment, page: Segment): Segment => ({ ...page, rows: [...s.rows, ...page.rows], pages: s.pages + 1, kinds: s.kinds, status: isBad(page) ? page.status : s.status })
  /** 读失败：旧行留着，标成没读全。 */
  const keep = (s: Segment, status: Segment['status'] = isBad(s) ? s.status : 'unreachable'): Segment => ({ ...s, status, stuck: true })
  function setRest(page: OpsResources) {
    others.value = page.otherRegions ?? ''
    left.value = page.regionsLeft
  }

  /** 换了一家：只放概况里读到的默认地域。 */
  function seed(page: OpsResources | undefined) {
    seededAt = ++round
    heldKind = ''
    working.value = ''
    queued.value = expanded.value = halted.value = failed.value = false
    kindOptions.value = []
    baseKinds.value = []
    segments.value = page ? [toSegment(page)] : []
    setRest(page ?? ({} as OpsResources))
    if (page) learn(page)
  }
  const mark = () => round
  /** 概况回来：默认地域只读过一页时换上，其他段不动；读概况期间表格自己读过的就不盖。 */
  function backfill(page: OpsResources | undefined, token = round) {
    if (token !== round && seededAt !== round) return
    const [first, ...rest] = segments.value
    if (!page) { if (!rest.length) segments.value = []; return }
    learn(page)
    const got = toSegment(page)
    if (first && first.id !== got.id) return seed(page)
    if (first && first.pages > 1) return
    segments.value = [got, ...rest]
    if (!rest.length && !(expanded.value && others.value)) setRest(page)
  }
  /** 换种类或整表重试：从默认地域第一页读起，点过「查看其他地域」就接着查。 */
  async function readFirst() {
    const mine = begin('first')
    queued.value = expanded.value
    failed.value = false
    try {
      const page = await list({})
      if (mine !== round) return
      learn(page)
      const got = toSegment(page)
      segments.value = [got]
      heldKind = d.kindFilter.value
      halted.value = false
      setRest(page)
      if (!heldKind && !isBad(got)) d.onDefault(page)
    } catch (e) {
      if (mine !== round) return
      queued.value = false
      if (!d.shut(e)) failed.value = true
    }
    finish(mine)
  }
  async function readOthers() {
    queued.value = false
    if (!others.value) return
    const mine = begin('regions')
    try {
      do {
        const cursor = others.value
        const page = await list({ otherRegions: cursor })
        if (mine !== round) return
        // 一个地域都没读到（清单没取到、凭据用不了）：不是查完了，游标留着还能再点。
        if (!page.regions?.length && isBad(toSegment(page))) throw new Error(page.status)
        learn(page)
        const got = (page.regions ?? []).map((r) => toSegment({ ...page, rows: page.rows.filter((x) => x.region === r.id) }, r))
        segments.value = [...segments.value, ...got]
        setRest(page)
        halted.value = got.length ? got.every(isLost) : others.value === cursor
      } while (!rows.value.length && others.value && !halted.value)
    } catch (e) {
      if (mine !== round) return
      halted.value = true
      if (!d.shut(e)) toast(t('ops.region.down'), { tone: 'bad' })
    }
    finish(mine)
  }
  async function readPage(s: Segment) {
    const mine = begin('page')
    try {
      const page = await list({ region: s.id, cursor: s.next })
      if (mine !== round) return
      learn(page)
      const got = toSegment(page)
      replace(s.id && isLost(got) ? keep(s, got.status) : append(s, got))
    } catch (e) {
      if (mine !== round) return
      if (!d.shut(e)) { if (s.id) replace(keep(s)); else failed.value = true }
    }
    complain([s.id])
    finish(mine)
  }
  /**
   * 把这几个地域各自从第 1 页读到原来的页数，读完整段替换；中途失败保留旧行。
   * 换种类还没读回来时旧段已经作废，改为按当前种类从头读。
   * onFail：没有地域概念的服务没读到时交给它说，表格不动；不给就换成整表的失败提示。
   */
  async function rebuild(ids: string[], onFail?: (why: unknown) => void) {
    if (working.value === 'first' || heldKind !== d.kindFilter.value || !segments.value.length) return readFirst()
    const mine = begin('rebuild')
    try {
      for (const s of segments.value.filter((x) => ids.includes(x.id))) {
        let got: Segment | undefined
        let first: OpsResources | undefined
        try {
          for (let n = 0; n < s.pages && (!got || got.next); n++) {
            const page = await list({ region: s.id, cursor: got?.next })
            if (mine !== round) return
            learn(page)
            const part = toSegment(page)
            first ??= page
            if (!s.id && onFail && isBad(part)) { onFail(part.status); return finish(mine) }
            if (s.id && isLost(part)) { got = keep(s, part.status); break }
            got = got ? append(got, part) : part
          }
        } catch (e) {
          if (mine === round && s.id) replace(keep(s))
          throw e
        }
        if (got) replace(got)
        if (got && first && !isBad(got) && got.id === segments.value[0]?.id && !heldKind) d.onDefault(first)
      }
    } catch (e) {
      if (mine !== round) return
      if (!d.shut(e) && !regional.value) { if (onFail) onFail(e); else failed.value = true }
    }
    complain(ids)
    finish(mine)
  }
  const retry = () => rebuild(segments.value.filter(isBad).map((s) => s.id))
  const rebuildRow = (row: OpsResource) => rebuild([(segments.value.find((s) => s.id === row.region) ?? segments.value[0])?.id ?? ''])
  /** 滚到底：先续已展开地域里还有下一页的，没有了再取下一批没读过的。 */
  async function more() {
    if (working.value || !hasMore.value) return
    const s = segments.value.find((x) => x.next && !x.stuck)
    await (s ? readPage(s) : readOthers())
  }
  function expand() {
    expanded.value = true
    halted.value = false
    if (working.value) queued.value = true
    else void readOthers()
  }

  // ── 说明 ──
  const nameOf = (id: string) => lt(names.value[nameKey(id)])
  const nameFor = (s: Segment) => nameOf(s.id) || t(segments.value.length > 1 ? 'ops.region.unknown' : 'ops.region.this')
  const nameAll = (xs: Segment[]) => (xs.length > 1 ? t('ops.region.many', { first: nameFor(xs[0]!), n: xs.length, rest: xs.length - 1 }) : nameFor(xs[0]!))
  function problems(xs: Segment[]) {
    const [lost, partial] = [xs.filter(isLost), xs.filter(isPartial)]
    return [lost.length ? t('ops.region.failed', { names: nameAll(lost) }) : '', partial.length ? t('ops.region.partial', { names: nameAll(partial) }) : ''].filter(Boolean)
  }
  function complain(ids: string[]) {
    const text = problems(segments.value.filter((s) => s.id && ids.includes(s.id)))
    if (text.length) toast(text.join(' · '), { tone: 'bad' })
  }
  const regionLabel = (row: OpsResource) => (row.region && regional.value ? nameOf(row.region) || t('ops.region.unknown') : row.region ?? '—')
  /** 查看途中的失败等停下再说。 */
  const bad = computed(() => (!reading.value && (!others.value || halted.value || !expanded.value) ? segments.value.filter(isBad) : []))
  const count = computed(() => {
    const open = !!others.value || segments.value.some(isBad)
    return open ? (total.value ? `${total.value}+` : '—') : total.value
  })
  const foot = computed(() => {
    const all = segments.value
    if (!all.length || all.every(isLost)) return ''
    const n = total.value
    const done = all.length - bad.value.filter(isLost).length
    const base = all.length === 1 ? (bad.value.length ? t('ops.table.count', { n }) : t('ops.region.one', { name: nameFor(all[0]!), n }))
      : !others.value && !bad.value.length ? t('ops.region.all', { done, n })
        : others.value && left.value ? t('ops.region.progress', { done, left: left.value, n }) : t('ops.region.checked', { done, n })
    return [...problems(bad.value), base].join(' · ')
  })
  const emptyText = computed(() => {
    const all = segments.value
    const good = all.filter((s) => !isBad(s))
    if (!good.length && all.every((s) => s.status === 'permission_denied')) return t('ops.region.denied', { names: all.length > 1 ? nameAll(all) : t('ops.region.this') })
    if (bad.value.length || !good.length) return problems(bad.value.length ? bad.value : all).join(' · ')
    const seen = [...new Set(good.flatMap((s) => s.kinds.filter((k) => k.status === 'ok').map((k) => k.kind)))]
    if (!seen.length) return t('ops.res.empty')
    const kinds = opsList(seen.map((k) => (KINDS.includes(k) ? t(`ops.kinds.${k}` as MessageKey) : d.kindLabel(k))))
    return !others.value && good.length === all.length && all.length > 1 ? t('ops.region.emptyAll', { n: all.length, kinds }) : t('ops.region.empty', { name: nameAll(good), kinds })
  })
  const nextLabel = computed(() => (!others.value ? '' : t(reading.value ? 'ops.region.reading' : segments.value.length > 1 ? 'ops.region.continue' : 'ops.region.more')))
  /** 第一项是不选种类时实际查的那几种（分地域的服务还不知道时写「种类」），其余是工具声明的可选值。 */
  const kindMenu = computed(() => {
    const [first, ...rest] = baseKinds.value.map(d.kindLabel)
    const label = !first ? t(regional.value ? 'ops.kind.any' : 'ops.filter.all') : rest.length ? t('ops.kind.many', { first, n: rest.length + 1, rest: rest.length }) : first
    return [{ value: '', label }, ...kindOptions.value.filter((k) => rest.length || k !== baseKinds.value[0]).map((k) => ({ value: k, label: d.kindLabel(k) }))]
  })
  /** 概况那一格：只说默认地域。 */
  function tile(serviceId: string, page: OpsResources | undefined) {
    const region = page?.regions?.[0]
    if (!page || !region) return undefined
    const name = lt(region.name ?? names.value[nameKey(region.id, serviceId)])
    return [name, t('ops.tile.resources', { n: segmentCount(toSegment(page)) })].filter(Boolean).join(' ')
  }

  return {
    segments, rows, regional, total, working, reading, failed, hasMore, bad, count, foot, emptyText, nextLabel, kindMenu,
    seed, mark, backfill, readFirst, rebuild, rebuildRow, retry, more, expand, regionLabel, tile,
  }
}
