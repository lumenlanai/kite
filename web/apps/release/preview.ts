// 单独打开时的宿主：?path=/paused&lang=en&theme=dark，前进后退照常。
import type { HostLink } from '../../packages/kite-app-ui/src'

const ROUTE = 'com.lumenlan.kite/route'
function route() {
  const q = new URLSearchParams(location.search)
  return { path: q.get('path') || '/', query: q.get('step') ? { step: q.get('step')! } : {} }
}
export function previewHost(): HostLink {
  const q = new URLSearchParams(location.search)
  const show = (path: string, query: Record<string, string>, replace: boolean) => {
    const next = new URLSearchParams(location.search)
    next.set('path', path)
    next.delete('step')
    if (query.step) next.set('step', query.step)
    const depth = (history.state?.depth ?? 0) + (replace ? 0 : 1)
    history[replace ? 'replaceState' : 'pushState']({ depth }, '', `?${next}`)
  }
  return {
    async request(method, params) {
      if (method === 'ui/initialize') return { hostContext: { theme: q.get('theme') === 'dark' ? 'dark' : 'light', locale: q.get('lang') === 'en' ? 'en-US' : 'zh-CN', [ROUTE]: route() } }
      if (method === 'kite/navigate') {
        const to = params as { path: string; query: Record<string, string>; replace: boolean }
        show(to.path, to.query, to.replace)
        return {}
      }
      if (method === 'kite/back') {
        const { fallback } = params as { fallback: { path: string; query: Record<string, string> } }
        if (history.state?.depth) history.back()
        else { show(fallback.path, fallback.query, true); dispatchEvent(new PopStateEvent('popstate')) }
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
