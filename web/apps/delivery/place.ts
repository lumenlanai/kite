// 停在哪里和云鸢地址之间的互换：/产品/版本/哪一页/哪一条，页签与筛选放在问号后面。
import { ref } from 'vue'
import type { KiteApp, KiteRoute } from '../../packages/kite-app-ui/src'
import type { DeliveryPlace, Place } from './types'

const PAGES: Place[] = ['sessions', 'reqs', 'output', 'accept', 'journey']
/** 界面里的名字 → 地址里的名字；tab 是云鸢自己用的参数名，应用带上它会被整次拒绝，所以写成 view */
const REST = { tab: 'view', kind: 'kind', folder: 'folder', status: 'status' } as const
const KEYS = Object.keys(REST) as (keyof typeof REST)[]
const plain = (s: string) => { try { return s === '-' ? '' : decodeURIComponent(s) } catch { return '' } }

function read(route: KiteRoute): DeliveryPlace {
  const [product = '', version = '', page, id] = route.path.split('/').slice(1).map(plain)
  const rest = Object.fromEntries(KEYS.flatMap((k) => (route.query[REST[k]] ? [[k, route.query[REST[k]]]] : [])))
  return { product, version, page: PAGES.find((p) => p === page), id: id || undefined, ...rest }
}
function write(p: DeliveryPlace): KiteRoute {
  // 中间空着的写成「-」：地址里不能有连着的两个斜杠
  const parts = [p.product, p.version, p.page, p.id].map((x) => encodeURIComponent(x || '-'))
  while (parts[parts.length - 1] === '-') parts.pop()
  return { path: `/${parts.join('/')}`, query: Object.fromEntries(KEYS.flatMap((k) => (p[k] ? [[REST[k], p[k]!]] : []))) }
}
const same = (a: DeliveryPlace, b: DeliveryPlace) => JSON.stringify(write(a)) === JSON.stringify(write(b))

/** 握手完成之后再调用：这时已经知道是从哪个地址打开的。 */
export function usePlace(app: Pick<KiteApp, 'route' | 'navigate' | 'onRoute'>) {
  const place = ref<DeliveryPlace>(read(app.route))
  /** 从哪几处走进来的，最近的在后 */
  const before: DeliveryPlace[] = []
  const show = (p: DeliveryPlace, replace: boolean) => {
    place.value = p
    void app.navigate({ ...write(p), replace }).catch(() => {})
  }
  app.onRoute((route) => {
    const p = read(route)
    if (same(p, place.value)) return
    // 用浏览器退回上一处时，把这一步也从走过的路里去掉
    if (before.length && same(p, before[before.length - 1])) before.pop()
    else before.push(place.value)
    place.value = p
  })
  return {
    place,
    go(p: DeliveryPlace) {
      if (same(p, place.value)) return
      before.push(place.value)
      show(p, false)
    },
    swap: (p: DeliveryPlace) => show(p, true),
    /** 退回上一处；直接打开里层、没有上一处时去 p */
    back: (p: DeliveryPlace) => show(before.pop() ?? p, true),
  }
}
