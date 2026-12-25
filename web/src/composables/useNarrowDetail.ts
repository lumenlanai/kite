// 左右两栏的页面在手机宽度上一次只显示一栏：先是左栏列表，点进某一项看详情，再返回列表。
// 显示哪一栏由 .wb-drill / .in-detail 两个类决定（styles/workbench.css，只在 ≤680 生效）；宽屏两栏都在，不受影响。
import { nextTick, ref, type Ref } from 'vue'
import { isNarrowViewport } from './useViewport'

export function useNarrowDetail(shell: Ref<HTMLElement | null>, startInDetail = false) {
  const detail = ref(startInDetail)
  // 被点的那个按钮随所在的一栏一起收起，焦点交给新显示的一栏。
  function focusOn(selector: string) {
    void nextTick(() => {
      if (isNarrowViewport()) shell.value?.querySelector<HTMLElement>(selector)?.focus({ preventScroll: true })
    })
  }
  function showDetail() {
    if (detail.value) return
    detail.value = true
    focusOn('.wb-back')
  }
  function backToList() {
    detail.value = false
    focusOn('.wb-item.on')
  }
  return { detail, showDetail, backToList }
}
