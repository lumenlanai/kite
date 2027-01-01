// 应用 / 插件页「全部」页签的数据：官方目录按查询条件分页取。
// 打开这一页签才取第一页（守则 #9：不全拉，也不并发拉 /v1/plugins 判已装）；
// 目录项自带 installId 时直接用它判已装。
// 搜索框里填安装地址时不去目录里搜；只认最后一次请求，旧请求晚回来就丢掉。
import { computed, reactive, ref, unref, watch, type Ref } from 'vue'
import { pluginsApi, type PluginListing } from '../../api/plugins'
import type { PluginView } from '../../wire/plugins'
import type { AddCategory, CatalogCategory } from './PluginAddFlow.vue'
import type { HubMode } from './usePluginsHub'

/** 搜索框里填的是一个安装地址（http:// 或 https:// 开头；能不能装由读取时的出站规则定）：「全部」页签只给「从这个地址安装」一行，不去目录里搜。 */
export const looksLikeInstallUrl = (q: string) => /^https?:\/\/\S+$/i.test(q.trim())
export const CATALOG_CATEGORIES: CatalogCategory[] = ['ops', 'product', 'other']

/** 一整张目录列表：搜索与浏览共用同一份，免得首屏按分类各发一次请求。 */
export interface CatalogPart {
  items: PluginListing[]
  next?: string
  loading: '' | 'first' | 'more'
  failed: '' | 'first' | 'more'
}
const blank = (): CatalogPart => ({ items: [], next: undefined, loading: '', failed: '' })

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

  /** cursor 给了就接在后面，没给从头取；refresh 只有点「重试」才带。 */
  async function fetchInto(cursor?: string, refresh = false) {
    const my = ++seq
    if (!cursor) { results.items = []; results.next = undefined }
    results.loading = cursor ? 'more' : 'first'
    results.failed = ''
    try {
      const ext = opts.ext?.value
      const page = await pluginsApi.catalog({
        q: query.value.trim() || undefined, category: category.value, cursor, kind: opts.kind,
        ...(ext ? { ext } : {}), ...(refresh ? { refresh } : {}),
      })
      if (my !== seq) return
      results.items.push(...page.items)
      results.next = page.nextCursor
      unconfigured.value = !!page.unconfigured
    } catch {
      if (my === seq) results.failed = cursor ? 'more' : 'first'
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
      ready.value = true
      return
    }
    void fetchInto()
  }
  /** 滚到底或「显示更多」：还有下一页才取；没读到的停在那里，等人点「重试」。 */
  function more() {
    if (!active() || results.loading || results.failed || !results.next) return
    void fetchInto(results.next)
  }
  /** 「重试」：重新读一次目录，从没读到的那一页接着来。 */
  function retry() {
    if (!active() || results.loading) return
    void fetchInto(results.failed === 'more' ? results.next : undefined, true)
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

  return { results, installedId, installedOf, unconfigured, ready, scrollTop, reload, more, retry, searching }
}
export type PluginCatalogState = ReturnType<typeof usePluginCatalog>
