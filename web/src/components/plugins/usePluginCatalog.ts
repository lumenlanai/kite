// 应用 / 插件页「全部」页签的数据：官方目录按查询条件分页取。
// 打开这一页签才取第一页（守则 #9：不全拉，也不并发拉 /v1/plugins 判已装）；
// 目录项自带 installId 时直接用它判已装；为空页但还有 nextCursor 时自动续取最多 3 轮，仍为空就转手动继续态。
// 搜索框里填安装地址时不去目录里搜；只认最后一次请求，旧请求晚回来就丢掉。
import { computed, reactive, ref, unref, watch, type Ref } from 'vue'
import { pluginsApi, type PluginListing } from '../../api/plugins'
import type { PluginView } from '../../wire/plugins'
import type { AddCategory, CatalogCategory } from './PluginAddFlow.vue'
import type { HubMode } from './usePluginsHub'

/** 搜索框里填的是一个安装地址（http:// 或 https:// 开头；能不能装由读取时的出站规则定）：「全部」页签只给「从这个地址安装」一行，不去目录里搜。 */
export const looksLikeInstallUrl = (q: string) => /^https?:\/\/\S+$/i.test(q.trim())
export const CATALOG_CATEGORIES: CatalogCategory[] = ['ops', 'product', 'other']

const MAX_AUTO_CONTINUE = 3

/** 一整张目录列表：搜索与浏览共用同一份，免得首屏按分类各发一次请求。 */
export interface CatalogPart {
  items: PluginListing[]
  next?: string
  loading: '' | 'first' | 'more'
  failed: '' | 'first' | 'more'
  /** 空页自动续取 3 轮后仍为空但有下一页：等用户点「继续查找」。 */
  manual: boolean
}
const blank = (): CatalogPart => ({ items: [], next: undefined, loading: '', failed: '', manual: false })

export interface PluginCatalogOptions {
  kind: HubMode
  ext?: Ref<string | undefined>
  /** 当前是否停在「全部」页签；不在时一次请求也不发。 */
  active: Ref<boolean>
  /** 已下载列表整份读过没有：读过就用它判已装，没读过就用目录项自带的 installId。 */
  installedComplete?: Ref<boolean>
}

export function usePluginCatalog(query: Ref<string>, category: Ref<AddCategory>, installed: Ref<PluginView[] | null>, opts: PluginCatalogOptions) {
  const found = computed(() => new Map((installed.value ?? []).filter((x) => x.kind === 'package').map((x) => [x.name, x])))
  const installedOf = (x: PluginListing) => found.value.get(x.name)
  const installedId = (x: PluginListing) => {
    if (opts.installedComplete?.value) {
      const hit = found.value.get(x.name)
      if (hit) return hit.installId
      return x.installId && (installed.value ?? []).some((p) => p.installId === x.installId) ? x.installId : undefined
    }
    return x.installId ?? found.value.get(x.name)?.installId
  }
  const unconfigured = ref(false)
  const results = reactive<CatalogPart>(blank())
  const ready = ref(false)
  const scrollTop = ref(0)
  let seq = 0
  let started = false
  let dirty = true
  const active = () => unref(opts.active)
  const searching = () => !!query.value.trim() && !looksLikeInstallUrl(query.value)

  async function fetchInto(cursor: string | undefined, more: boolean) {
    const my = ++seq
    if (!more) {
      results.items = []
      results.next = undefined
      results.loading = 'first'
      results.failed = ''
      results.manual = false
    } else {
      results.loading = 'more'
      results.failed = ''
      results.manual = false
    }
    let next = cursor
    let rounds = 0
    try {
      for (;;) {
        const ext = opts.ext ? opts.ext.value : undefined
        const page = await pluginsApi.catalog({
          q: query.value.trim() || undefined,
          category: category.value,
          cursor: next,
          kind: opts.kind,
          ...(ext ? { ext } : {}),
        })
        if (my !== seq) return
        if (!more && rounds === 0) results.items = page.items
        else results.items.push(...page.items)
        results.next = page.nextCursor
        unconfigured.value = !!page.unconfigured
        if (page.items.length > 0) { results.manual = false; break }
        if (page.nextCursor) {
          if (rounds < MAX_AUTO_CONTINUE) {
            rounds++
            next = page.nextCursor
            results.loading = 'more'
            continue
          }
          results.manual = true
          break
        }
        results.manual = false
        break
      }
    } catch {
      if (my !== seq) return
      results.failed = more ? 'more' : 'first'
    } finally {
      if (my === seq) {
        results.loading = ''
        ready.value = true
      }
    }
  }

  function reload() {
    if (!active()) { dirty = true; return }
    dirty = false
    if (looksLikeInstallUrl(query.value)) {
      seq++
      results.items = []
      results.next = undefined
      results.loading = ''
      results.failed = ''
      results.manual = false
      ready.value = true
      return
    }
    void fetchInto(undefined, false)
  }
  /** 这一页的「显示更多」或「重试」：还有下一页才取。 */
  function more() {
    if (!active()) return
    if (results.loading) return
    if (results.failed === 'first') { reload(); return }
    if (!results.next) return
    void fetchInto(results.next, true)
  }

  let timer: ReturnType<typeof setTimeout> | undefined
  watch(query, () => {
    if (!active()) { dirty = true; return }
    clearTimeout(timer)
    // 到点时已经切走：reload 只记下「要重取」，切回来按新词拉。
    timer = setTimeout(reload, 250)
  })
  watch(category, () => {
    if (!active()) { dirty = true; return }
    reload()
  })
  if (opts.ext) watch(opts.ext, () => { if (!active()) { dirty = true; return } reload() })
  watch(opts.active, (on) => {
    if (!on) return
    if (!started || dirty) { started = true; reload() }
  }, { immediate: true })

  return { results, installedId, installedOf, unconfigured, ready, scrollTop, reload, more, searching }
}
export type PluginCatalogState = ReturnType<typeof usePluginCatalog>
