// 开发时单独打开用的宿主：?path=/paused&lang=en&theme=dark，前进后退照常。
// ?empty 一份步骤都没有；?no=app_disabled 读什么都被挡；?act=flow_rev_conflict 开始和控制被挡。
import { KiteAppError, type HostLink } from '../../packages/kite-app-ui/src'
import { sampleHost } from './sample'

const ROUTE = 'com.lumenlan.kite/route', KEYS = ['step', 'start', 'version']
function route() {
  const q = new URLSearchParams(location.search)
  return { path: q.get('path') || '/', query: Object.fromEntries(KEYS.flatMap((k) => (q.get(k) ? [[k, q.get(k)!]] : []))) }
}
export function previewHost(): HostLink {
  const q = new URLSearchParams(location.search)
  const show = (path: string, query: Record<string, string>, replace: boolean) => {
    const next = new URLSearchParams(location.search)
    next.set('path', path)
    for (const k of KEYS) { next.delete(k); if (query[k]) next.set(k, query[k]) }
    const depth = (history.state?.depth ?? 0) + (replace ? 0 : 1)
    history[replace ? 'replaceState' : 'pushState']({ depth }, '', `?${next}`)
  }
  const sample = sampleHost({ empty: q.has('empty'), no: q.get('no') ?? '', act: q.get('act') ?? '' })
  return {
    async request(method, params) {
      if (method === 'tools/call') {
        const { name, arguments: args } = params as { name: string; arguments: Record<string, unknown> }
        const got = sample.answer(name, args)
        if (got.status === 'failed') throw new KiteAppError('', 'mcp_tool_failed', -32008, { toolCode: got.code })
        return got.result
      }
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
    onNotification(handler) {
      addEventListener('popstate', () => handler('ui/notifications/host-context-changed', { [ROUTE]: route() }))
      sample.watch((e) => handler('ui/notifications/host-context-changed', { runs: [e] }))
    },
    close() {},
  }
}
