// 会话操作并进页头那一行之后，行内放不下时收进「更多」：宽度按页头（.ch）的实际宽度判，不按视口——
// 侧栏、列表占掉多少都算在内。极客模式的会话舞台与对话模式的对话页共用这一个判据，两边退让规则一致。
import { nextTick, onMounted, onUnmounted, ref, watch, type Ref } from 'vue'

const HEAD_BAR_COMPACT_BELOW = 1180

export function useHeadBarCompact(barTarget: Ref<HTMLElement | null | undefined>) {
  const compact = ref(false)
  let observer: ResizeObserver | null = null
  function watchHost() {
    observer?.disconnect()
    observer = null
    const host = barTarget.value?.closest<HTMLElement>('.ch') ?? null
    if (!host || typeof ResizeObserver === 'undefined') {
      compact.value = false
      return
    }
    observer = new ResizeObserver(() => { compact.value = host.clientWidth < HEAD_BAR_COMPACT_BELOW })
    observer.observe(host)
    compact.value = host.clientWidth < HEAD_BAR_COMPACT_BELOW
  }
  watch(barTarget, () => nextTick(watchHost))
  onMounted(watchHost)
  onUnmounted(() => { observer?.disconnect(); observer = null })
  return compact
}
