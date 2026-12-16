// 插件页「可添加」区的数据：官方目录按搜索词与分类在服务端取，分页（nextCursor），滚到底取下一页。
// 状态放在整页外壳里（不随总览视图卸载），从安装确认「‹ 返回」时搜索结果、已取到的页和滚动位置都还在。
// 只认最后一次请求：搜索词或分类变了从头取，先发的旧请求晚回来就丢掉。
import { ref, watch, type Ref } from 'vue'
import { pluginsApi, type PluginListing } from '../../api/plugins'
import type { AddCategory } from './PluginAddFlow.vue'

/** 搜索框里填的是一个安装地址：「可添加」区只给「从这个地址安装」一行，不去目录里搜。 */
export const looksLikeInstallUrl = (q: string) => /^https:\/\/\S+$/.test(q.trim())

export function usePluginCatalog(query: Ref<string>, category: Ref<AddCategory>) {
  const items = ref<PluginListing[]>([])
  const next = ref<string | undefined>()
  /** first：第一页在路上；more：下一页在路上。 */
  const loading = ref<'' | 'first' | 'more'>('')
  const failed = ref<'' | 'first' | 'more'>('')
  /** 总览视图离开时记下的滚动位置。 */
  const scrollTop = ref(0)
  let seq = 0

  async function fetchPage(cursor?: string) {
    const my = ++seq
    loading.value = cursor ? 'more' : 'first'
    failed.value = ''
    try {
      const page = await pluginsApi.catalog({ q: query.value.trim() || undefined, category: category.value, cursor })
      if (my !== seq) return
      items.value = cursor ? [...items.value, ...page.items] : page.items
      next.value = page.nextCursor
    } catch {
      if (my !== seq) return
      failed.value = cursor ? 'more' : 'first'
    } finally {
      if (my === seq) loading.value = ''
    }
  }
  function reload() {
    items.value = []
    next.value = undefined
    if (looksLikeInstallUrl(query.value)) { seq++; loading.value = ''; failed.value = ''; return }
    void fetchPage()
  }
  function more() {
    if (!next.value || loading.value) return
    void fetchPage(next.value)
  }

  let timer: ReturnType<typeof setTimeout> | undefined
  watch(query, () => {
    clearTimeout(timer)
    timer = setTimeout(reload, 250)
  })
  watch(category, reload)
  reload()

  return { items, next, loading, failed, scrollTop, reload, more }
}
export type PluginCatalogState = ReturnType<typeof usePluginCatalog>
