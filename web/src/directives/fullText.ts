import type { Directive } from 'vue'

// v-full-text：文字被省略（单行省略号或多行截断）时，鼠标移上去 / 键盘聚焦到它，浮出全文。
// 没被截断就什么都不出——不给完整显示的文字再叠一层重复的提示。
//
// 不用原生 title：它出得慢、样式跟不上主题，也不会判断「到底有没有被截断」。
// 提示挂在最近的 <dialog open> 里（弹框处在浏览器顶层，挂到 body 上会被它盖住），否则挂 body。

type El = HTMLElement & { __fullText?: { text: string; cleanup: () => void } }

let tip: HTMLDivElement | null = null
let showTimer: ReturnType<typeof setTimeout> | undefined

function truncated(el: HTMLElement): boolean {
  return el.scrollWidth > el.clientWidth + 1 || el.scrollHeight > el.clientHeight + 1
}

function hide() {
  clearTimeout(showTimer)
  if (tip) {
    tip.remove()
    tip = null
  }
}

function show(el: El) {
  const text = el.__fullText?.text?.trim()
  if (!text || !truncated(el)) return
  hide()
  const host = (el.closest('dialog[open]') as HTMLElement | null) ?? document.body
  const node = document.createElement('div')
  node.className = 'kite-full-text'
  node.setAttribute('role', 'tooltip')
  node.textContent = text
  Object.assign(node.style, {
    position: 'fixed',
    zIndex: '2147483000',
    maxWidth: 'min(380px, calc(100vw - 24px))',
    maxHeight: '50vh',
    overflow: 'auto',
    padding: '8px 10px',
    borderRadius: '8px',
    background: 'var(--ink, #18222E)',
    color: 'var(--paper, #F4F7FA)',
    font: '12.5px/1.6 inherit',
    whiteSpace: 'pre-wrap',
    overflowWrap: 'anywhere',
    boxShadow: '0 10px 28px rgba(0,0,0,.28)',
    pointerEvents: 'none',
    opacity: '0',
    transition: 'opacity .12s ease-out',
    left: '0px',
    top: '0px',
  } satisfies Partial<CSSStyleDeclaration>)
  host.appendChild(node)
  // 先放上去量尺寸，再决定摆在上方还是下方、左右夹在视口里。
  const r = el.getBoundingClientRect()
  const w = node.offsetWidth
  const h = node.offsetHeight
  const gap = 8
  let top = r.top - h - gap
  if (top < 8) top = Math.min(window.innerHeight - h - 8, r.bottom + gap)
  const left = Math.max(8, Math.min(window.innerWidth - w - 8, r.left))
  node.style.left = `${Math.round(left)}px`
  node.style.top = `${Math.round(top)}px`
  requestAnimationFrame(() => {
    node.style.opacity = '1'
  })
  tip = node
}

function bind(el: El, text: string) {
  const enter = () => {
    clearTimeout(showTimer)
    showTimer = setTimeout(() => show(el), 280)
  }
  el.addEventListener('mouseenter', enter)
  el.addEventListener('focus', enter)
  el.addEventListener('mouseleave', hide)
  el.addEventListener('blur', hide)
  el.addEventListener('mousedown', hide)
  window.addEventListener('scroll', hide, true)
  el.__fullText = {
    text,
    cleanup: () => {
      el.removeEventListener('mouseenter', enter)
      el.removeEventListener('focus', enter)
      el.removeEventListener('mouseleave', hide)
      el.removeEventListener('blur', hide)
      el.removeEventListener('mousedown', hide)
      window.removeEventListener('scroll', hide, true)
    },
  }
}

export const vFullText: Directive<El, string | undefined | null> = {
  mounted(el, binding) {
    bind(el, binding.value ?? '')
  },
  updated(el, binding) {
    if (el.__fullText) el.__fullText.text = binding.value ?? ''
  },
  beforeUnmount(el) {
    el.__fullText?.cleanup()
    hide()
  },
}
