// 插件页「全部」页签的数据：官方目录按分类分节（运维 / 产品 / 办公与协作），搜索时换成一张不分节的结果表。
// 状态放在设置 · 插件外壳里（不随列表页卸载），从安装确认、详情回来时搜索词、已取到的页和滚动位置都还在。
// 分节：每一类各取一次第一页（GET /v1/plugins/catalog?category=<类>），这一类还有下一页时节末给「显示更多」，点了才取，
// 新的项只追加在这一节末尾。搜索：一次取 category=<选中的类或 all>&q=<词>，滚到底按 nextCursor 取下一页。
// 装没装以「已下载」那一份列表为准（installedId），不看目录里带的：装上、卸载之后两个页签说的是同一件事，不用重取目录。
// 只认最后一次请求：搜索词或分类变了从头取，先发的旧请求晚回来就丢掉。
import { computed, reactive, ref, watch, type Ref } from 'vue'
import { pluginsApi, type PluginListing } from '../../api/plugins'
import type { PluginView } from '../../wire/plugins'
import type { AddCategory, CatalogCategory } from './PluginAddFlow.vue'

/** 搜索框里填的是一个安装地址（http:// 或 https:// 开头；能不能装由读取时的出站规则定）：「全部」页签只给「从这个地址安装」一行，不去目录里搜。 */
export const looksLikeInstallUrl = (q: string) => /^https?:\/\/\S+$/i.test(q.trim())
export const CATALOG_CATEGORIES: CatalogCategory[] = ['ops', 'product', 'other']

/** 一段目录：一节（分节时）或整张搜索结果（搜索时）。first：第一页在路上；more：下一页在路上。 */
export interface CatalogPart {
  items: PluginListing[]
  next?: string
  loading: '' | 'first' | 'more'
  failed: '' | 'first' | 'more'
}
const blank = (): CatalogPart => ({ items: [], next: undefined, loading: '', failed: '' })

export function usePluginCatalog(query: Ref<string>, category: Ref<AddCategory>, installed: Ref<PluginView[] | null>) {
  const found = computed(() => new Map((installed.value ?? []).filter((x) => x.kind === 'package').map((x) => [x.name, x])))
  const installedOf = (x: PluginListing) => found.value.get(x.name)
  const installedId = (x: PluginListing) => installedOf(x)?.installId
  /** 没有设置插件目录：整页说明原因与下一步，不分节。 */
  const unconfigured = ref(false)
  const sections = reactive<Record<CatalogCategory, CatalogPart>>({ ops: blank(), product: blank(), other: blank() })
  const results = reactive<CatalogPart>(blank())
  /** 列表页离开时记下的滚动位置。 */
  const scrollTop = ref(0)
  const seq: Record<string, number> = {}

  async function fetchInto(key: string, part: CatalogPart, cat: AddCategory, q: string | undefined, cursor?: string) {
    const my = (seq[key] = (seq[key] ?? 0) + 1)
    part.loading = cursor ? 'more' : 'first'
    part.failed = ''
    try {
      const page = await pluginsApi.catalog({ q, category: cat, cursor })
      if (my !== seq[key]) return
      part.items = cursor ? [...part.items, ...page.items] : page.items
      part.next = page.nextCursor
      unconfigured.value = !!page.unconfigured
    } catch {
      if (my !== seq[key]) return
      part.failed = cursor ? 'more' : 'first'
    } finally {
      if (my === seq[key]) part.loading = ''
    }
  }
  const searching = () => !!query.value.trim() && !looksLikeInstallUrl(query.value)
  /** 分节时显示哪几节：选了分类只显示那一类。 */
  const shownCats = () => (category.value === 'all' ? CATALOG_CATEGORIES : [category.value])

  function reload() {
    for (const k of Object.keys(seq)) seq[k]++
    Object.assign(results, blank())
    for (const c of CATALOG_CATEGORIES) Object.assign(sections[c], blank())
    if (looksLikeInstallUrl(query.value)) return
    if (searching()) { void fetchInto('q', results, category.value, query.value.trim()); return }
    for (const c of shownCats()) void fetchInto(c, sections[c], c, undefined)
  }
  /** 分节：这一节的「显示更多」或「重试」；不传 = 搜索结果到底取下一页（或重试）。 */
  function more(c?: CatalogCategory) {
    const part = c ? sections[c] : results
    if (part.loading) return
    const key = c ?? 'q'
    const cat: AddCategory = c ?? category.value
    const q = c ? undefined : query.value.trim()
    if (part.failed === 'first') { void fetchInto(key, part, cat, q); return }
    if (part.next) void fetchInto(key, part, cat, q, part.next)
  }

  let timer: ReturnType<typeof setTimeout> | undefined
  watch(query, () => {
    clearTimeout(timer)
    timer = setTimeout(reload, 250)
  })
  watch(category, reload)
  reload()

  return { sections, results, installedId, installedOf, unconfigured, scrollTop, reload, more, searching, shownCats }
}
export type PluginCatalogState = ReturnType<typeof usePluginCatalog>
