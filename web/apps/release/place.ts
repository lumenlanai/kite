// 停在哪里和云鸢地址之间的互换：/产品/某一次，正在看哪一步的输出放在问号后面；别处请这里开始一次时，问号后面是用途和版本。
import { onBeforeUnmount, ref } from 'vue'
import type { KiteApp, KiteRoute } from '../../packages/kite-app-ui/src'
import type { FlowKind } from '../../src/wire/flows'

export interface ReleasePlace { product?: string; run?: string; step?: string; /** 打开这个产品就填好版本，等用户点「继续」 */ start?: FlowKind; version?: string }

const plain = (s: string) => { try { return decodeURIComponent(s) } catch { return '' } }
function read(route: KiteRoute): ReleasePlace {
  const [product, run] = route.path.split('/').slice(1).map(plain)
  const start = !run && product ? (['release', 'environment'] as const).find((k) => k === route.query.start) : undefined
  return { product: product || undefined, run: run || undefined, step: (run && route.query.step) || undefined, start, version: start && route.query.version }
}
const write = (p: ReleasePlace): KiteRoute => ({
  path: `/${[p.product, p.run].filter(Boolean).map((x) => encodeURIComponent(x!)).join('/')}`,
  query: { ...(p.step ? { step: p.step } : {}), ...(p.start ? { start: p.start, ...(p.version ? { version: p.version } : {}) } : {}) },
})

export function usePlace(app: Pick<KiteApp, 'route' | 'navigate' | 'onRoute' | 'back'>) {
  const place = ref<ReleasePlace>(read(app.route))
  onBeforeUnmount(app.onRoute((route) => { place.value = read(route) }))
  const go = (p: ReleasePlace, replace = false) => {
    place.value = p
    void app.navigate({ ...write(p), replace }).catch(() => {})
  }
  /** 退回上一处；直接打开这一页时没有上一处，退到上一层 */
  const back = (parent: ReleasePlace) => void app.back(write(parent)).catch(() => {})
  return { place, go, back }
}
