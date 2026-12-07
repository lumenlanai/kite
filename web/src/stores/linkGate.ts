// 对话、Markdown 和终端中的链接统一从这里打开。
// 生态站点直接新标签页打开；别的网址交给 ExternalLinkDialog（全站只挂一个）确认；认不出的协议什么也不做。
// 全站不用浏览器原生 confirm / alert（守门测试 src/noNativeDialogs.test.ts）。
import { defineStore } from 'pinia'
import { ref } from 'vue'
import { anchorOf, type DialogAnchor } from '../lib/dialogMotion'
import { isEcosystemUrl, parseWebUrl } from '../lib/externalLinks'

export const useLinkGateStore = defineStore('linkGate', () => {
  const pending = ref<URL | null>(null)
  const anchor = ref<DialogAnchor | null>(null)

  function open(raw: string, from?: Element | Event | null): 'opened' | 'asking' | 'ignored' {
    const u = parseWebUrl(raw)
    if (!u) return 'ignored'
    if (isEcosystemUrl(u)) {
      window.open(u.href, '_blank', 'noopener,noreferrer')
      return 'opened'
    }
    anchor.value = anchorOf(from ?? null)
    pending.value = u
    return 'asking'
  }
  function proceed() {
    const u = pending.value
    pending.value = null
    if (u) window.open(u.href, '_blank', 'noopener,noreferrer')
  }
  function dismiss() {
    pending.value = null
  }
  return { pending, anchor, open, proceed, dismiss }
})
