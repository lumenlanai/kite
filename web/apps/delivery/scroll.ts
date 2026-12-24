// 清单的滚动位置与已经展开的行数：进第三层再回来，停在原处。回到首页后重新开始。
import { nextTick, onBeforeUnmount, onMounted, ref, watch, type Ref } from 'vue'
import { narrow } from './narrow'

const kept = new Map<string, { top: number; shown: number }>()
export const forget = () => kept.clear()

/** key 标明是哪一份清单（页、页签、筛选、文件夹）；窄屏记整页的位置，宽屏记清单自己的。 */
export function useList(root: Ref<HTMLElement | undefined>, key: () => string, total: () => number, page: number) {
  const shown = ref(page)
  const box = () => root.value?.querySelector<HTMLElement>('[data-testid=k-table-scroll]')
  const grow = () => { if (shown.value < total()) shown.value += page }
  function save(event?: Event) {
    if (narrow.value ? event?.target !== document : event?.target !== box()) return
    kept.set(key(), { top: narrow.value ? scrollY : box()!.scrollTop, shown: shown.value })
    if (narrow.value && innerHeight + scrollY > document.documentElement.scrollHeight - 200) grow()
  }
  async function restore() {
    const was = kept.get(key())
    shown.value = was?.shown ?? page
    await nextTick()
    if (narrow.value) scrollTo(0, was?.top ?? 0)
    else if (box()) box()!.scrollTop = was?.top ?? 0
  }
  onMounted(() => { addEventListener('scroll', save, { capture: true, passive: true }); void restore() })
  onBeforeUnmount(() => removeEventListener('scroll', save, { capture: true }))
  watch(key, () => void restore(), { flush: 'post' })
  return { shown, grow }
}
