// 单独打开时的宿主：?path=/paused&lang=en&theme=dark，前进后退照常。
import type { HostLink } from '../../packages/kite-app-ui/src'

const ROUTE = 'com.lumenlan.kite/route'
function route() {
  const q = new URLSearchParams(location.search)
  return { path: q.get('path') || '/', query: q.get('step') ? { step: q.get('step')! } : {} }
}
export function previewHost(): HostLink {
  const q = new URLSearchParams(location.search)
  return {
    async request(method, params) {
      if (method === 'ui/initialize') return { hostContext: { theme: q.get('theme') === 'dark' ? 'dark' : 'light', locale: q.get('lang') === 'en' ? 'en-US' : 'zh-CN', [ROUTE]: route() } }
      if (method === 'kite/navigate') {
        const to = params as { path: string; query: Record<string, string>; replace: boolean }
        const next = new URLSearchParams(location.search)
        next.set('path', to.path)
        next.delete('step')
        if (to.query.step) next.set('step', to.query.step)
        history[to.replace ? 'replaceState' : 'pushState'](null, '', `?${next}`)
        return {}
      }
      if (method === 'ui/open-link') window.open((params as { url: string }).url, '_blank', 'noopener')
      return {}
    },
    notify() {},
    onNotification(handler) { addEventListener('popstate', () => handler('ui/notifications/host-context-changed', { [ROUTE]: route() })) },
    close() {},
  }
}
