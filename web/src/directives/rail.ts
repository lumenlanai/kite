// v-rail（工作台左栏）：左栏只有一个选中块，选中项变化时它带着线上的亮点弹性滑过去。
// 观察列表里 .wb-item.on 的变化（点击、路由、筛选都会改 class），量位置后移动指示块。
import type { Directive } from 'vue'

type El = HTMLElement & { __rail?: { ind: HTMLElement; bead: HTMLElement; mo: MutationObserver; ro: ResizeObserver; raf: number; schedule: () => void } }

function place(el: El) {
  const st = el.__rail
  if (!st) return
  const on = el.querySelector<HTMLElement>('.wb-item.on, .wb-tree-row.on')
  if (!on) { st.ind.style.opacity = '0'; st.bead.style.opacity = '0'; return }
  st.ind.style.opacity = '1'
  st.bead.style.opacity = '1'
  st.ind.style.height = `${on.offsetHeight}px`
  st.ind.style.transform = `translateY(${on.offsetTop}px)`
  // 亮珠单独一层、盖在线上面，落在选中项第一行文字的中线上
  st.bead.style.transform = `translateY(${on.offsetTop + 15}px)`
}

export const rail: Directive<El> = {
  mounted(el) {
    const ind = document.createElement('div')
    ind.className = 'wb-rail-ind'
    ind.setAttribute('aria-hidden', 'true')
    el.prepend(ind)
    const bead = document.createElement('div')
    bead.className = 'wb-rail-bead'
    bead.setAttribute('aria-hidden', 'true')
    el.append(bead)
    const schedule = () => { cancelAnimationFrame(st.raf); st.raf = requestAnimationFrame(() => place(el)) }
    const st = { ind, bead, raf: 0, schedule, mo: new MutationObserver(schedule), ro: new ResizeObserver(schedule) }
    el.__rail = st
    st.mo.observe(el, { subtree: true, childList: true, attributes: true, attributeFilter: ['class'] })
    st.ro.observe(el)
    // 子级展开收起是 CSS 过渡（不改 class 也不改容器尺寸）：过渡结束时再量一次，选中块跟上被挤动的那一项。
    el.addEventListener('transitionend', schedule)
    // 首帧不做动画，直接落位
    ind.style.transition = 'none'
    bead.style.transition = 'none'
    place(el)
    requestAnimationFrame(() => { ind.style.transition = ''; bead.style.transition = '' })
  },
  unmounted(el) {
    const st = el.__rail
    if (!st) return
    cancelAnimationFrame(st.raf)
    st.mo.disconnect()
    st.ro.disconnect()
    el.removeEventListener('transitionend', st.schedule)
  },
}
