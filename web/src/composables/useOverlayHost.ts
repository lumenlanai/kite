import { getCurrentInstance } from 'vue'

// 组件内 fixed 弹框的 Teleport 目标：会话页骨架 .conv-body 是尺寸容器，fixed 遮罩留在里面会按它定位、
// 被关在对话区里，所以挂到 body；组件开在模态 <dialog open> 里时挂进那个 dialog，否则盖不过它。
// 只能在 setup 里调用；返回的函数在模板里用：<Teleport :to="overlayHost()">。
export function useOverlayHost(): () => HTMLElement | 'body' {
  const inst = getCurrentInstance()
  if (!inst) throw new Error('useOverlayHost() must be called inside setup()')
  return () => {
    const el = inst.proxy?.$el as Node | null | undefined
    const at = el instanceof Element ? el : el?.parentElement
    return at?.closest<HTMLElement>('dialog[open]') ?? 'body'
  }
}
