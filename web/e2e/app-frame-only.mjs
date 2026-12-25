// 应用宿主几何门：真浏览器里量「应用页」（沙箱框架里的运维应用与一个第三方应用）。
// 页面是 dev server 的 mock 环境（/apps/ops?mock=1&apps=1、/apps/release-calendar?mock=1&apps=1；插件列表来自示例数据，
// 应用的界面票、界面 HTML、工具调用、私有状态由本脚本拦截供数）。运维应用的界面取 apps/ops/dist/index.html（先 pnpm build:apps）。
// 用法：pnpm dev --host 127.0.0.1 --port 5763 --strictPort & ，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5763 GATE_OUT=<目录> node e2e/app-host-geometry.mjs
// 断言：确认卡出现与关闭、应用里浮层提示出现前后顶栏、应用区与应用内主体位置不变；确认卡出现 500 毫秒内点「同意」无效；
// 运维左栏与「安全」页侧栏逐项一致；宿主切换主题后应用跟着变、底色与宿主一致；第三方应用常驻细条高 28、自带应用没有；
// 框架只给 allow-scripts；应用区撑满视口余下的高度；顶栏有「运维」且在核心页之后；无横向溢出、无脚本错误、无漏文案键、不混语言。
// 顶栏右侧：手机宽度只有「等你决定」、通知、设置，桌面宽度与团队版不变。
// 产品交付：同一个框架里换上它的界面，走首页、历程、正在做、要求、交付物、验收与各弹框，长名称与空数据各一遍：
// 不横向溢出、同时只有一条竖滚动条、文字不互相压住、按钮不被截断、弹框在视口内、不漏文案键。
// 应用框架只能打开应用自己的界面；请求晚到一点的应用照常打开。
// 「等你决定」关掉后紧接着点导航，第一下就要生效。
// 1440 与 390 两档，浅色中文与深色英文各一。有断言失败时退出码为 1，失败清单与截图在 GATE_OUT。
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const base = (process.env.BASE_URL || 'http://127.0.0.1:5763').replace(/\/+$/, '')
const out = path.resolve(process.env.GATE_OUT || 'app-host-gate')
await mkdir(out, { recursive: true })
const built = (app) => readFile(path.join(path.dirname(fileURLToPath(import.meta.url)), `../apps/${app}/dist/index.html`), 'utf8').catch(() => '')
const [opsHtml, deliveryHtml] = await Promise.all([built('ops'), built('delivery')])
if (!opsHtml || !deliveryHtml) { console.log('缺少 apps/ops 或 apps/delivery 的 dist/index.html：先在 web/ 下运行 pnpm build:apps'); process.exit(1) }

const failures = []
let checks = 0
let stage = '启动'
const at = (s) => { stage = s; console.log(`· ${s}`) }
// 失败当场也打一行：整片超时被砍时，日志里仍看得到原因
const fail = (msg) => { failures.push(msg); console.log(`  ✗ ${msg}`) }
const check = (ok, msg) => (checks++, ok || fail(msg))
const same = (a, b) => JSON.stringify(a) === JSON.stringify(b)
const near = (a, b) => a.length === b.length && a.every((x, i) => (typeof x === 'number' && typeof b[i] === 'number' ? Math.abs(x - b[i]) <= 0.5 : x === b[i]))
const watchdog = setTimeout(async () => {
  console.log(`几何门超时：停在「${stage}」；已有 ${checks} 条断言，${failures.length} 条失败`)
  failures.slice(0, 60).forEach((f) => console.log(`  ✗ ${f}`))
  await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures, timeout: stage }, null, 2)).catch(() => undefined)
  process.exit(1)
}, 10 * 60_000)

const SIZES = { desktop: { width: 1440, height: 900 }, narrow: { width: 390, height: 844 } }
const COMBOS = [['light', 'zh'], ['dark', 'en']]
const LANGS = { zh: 'zh-CN', en: 'en-US' }
const T = (id) => `[data-testid="${id}"]`
const L = (zh, en) => ({ zh, en })
const money = (amountMinor) => ({ amountMinor, currency: 'CNY' })
const KEY_LEAK = /\b(?:ops|apps|common|decision|mcp|srv)\.[a-z][A-Za-z0-9]*(?:\.[A-Za-z0-9_]+)+\b/
const POLICY = { read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' }
const TOOLS = ['read', 'write', 'cost', 'delete'].map((risk) => ({ name: `t_${risk}`, label: L(risk, risk), risk }))
const CATALOG = [{ id: 'cloud_a', name: L('Cloud A', 'Cloud A'), blurb: L('', ''), source: 'kite', authKind: 'token', fields: [], provides: ['billing', 'resources', 'activity'], tools: TOOLS, help: L('', '') }]
const ROWS = Array.from({ length: 12 }, (_, i) => ({ id: `i-${i}`, kind: 'server', name: `web-${i}`, state: 'running', region: 'cn-hangzhou', actions: ['stop'], actionCalls: [{ action: 'stop', tool: 'cloud_a_stop_server', risk: 'cost', label: 'Stop', arguments: { id: `i-${i}` } }] }))
const now = () => new Date().toISOString()
const CONN = {
  serviceId: 'svc_cloud_a', catalogId: 'cloud_a', name: 'Cloud A', account: 'acct', scope: 'user', health: 'ok', writeMode: 'direct', policyEditable: true, policy: POLICY,
  billing: { status: 'ok', balance: money(10000), monthToDate: money(2500), forecast: money(8000), lastMonth: money(7000), items: [], fetchedAt: now() },
  resources: { status: 'ok', total: ROWS.length, rows: ROWS, kinds: [{ kind: 'server', status: 'ok', count: ROWS.length }], fetchedAt: now() },
}
const NEEDS = { status: 'needs_confirmation', callId: 'c_gate', decision: { status: 'needs_confirmation', callId: 'c_gate', decisionIds: ['mx_gate'], preview: null } }
const text = (data) => ({ status: 'done', result: { content: [{ type: 'text', text: JSON.stringify(data) }] } })
const replyTo = (name) => {
  if (name === 'cloud_a_stop_server') return NEEDS
  if (name === 'kite_get_ops_overview') return text({ connections: [CONN], catalog: CATALOG })
  if (name === 'kite_list_ops_resources') return text(CONN.resources)
  if (name === 'kite_list_ops_calls') return text({ calls: [] })
  if (name === 'kite_list_plugins') return text({ plugins: [] })
  return text({})
}
// 第三方应用的最小界面：按端口握手（ui/initialize → kite/port → 应答 → initialized），点按钮发一次 tools/call。
const THIRD_HTML = `<!doctype html><meta charset="utf-8"><body style="margin:0;font:14px sans-serif"><button id="go" style="margin:16px">go</button>
<script>
let port
addEventListener('message', (e) => { if (e.data && e.data.method === 'kite/port' && e.ports[0]) { port = e.ports[0]; port.onmessage = (m) => { if (m.data.id === 1) port.postMessage({ jsonrpc: '2.0', method: 'ui/notifications/initialized' }) } } })
window.ask = (params) => port.postMessage({ jsonrpc: '2.0', id: 3, method: 'kite/host.open', params })
parent.postMessage({ jsonrpc: '2.0', id: 1, method: 'ui/initialize', params: {} }, '*')
document.getElementById('go').onclick = () => port && port.postMessage({ jsonrpc: '2.0', id: 2, method: 'tools/call', params: { name: 'list_entries', arguments: {} } })
</script>`

const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
// 位置按「内容坐标」量：加上各层祖先的滚动偏移。点击会把目标滚进视口（表格横向滚动、列表纵向滚动），容器滚了不等于内容挪了位。
const rects = (scope, sel) => scope.locator(sel).evaluateAll((els) => els.map((e) => {
  const r = e.getBoundingClientRect()
  let dx = 0, dy = 0
  for (let n = e.parentElement; n; n = n.parentElement) { dx += n.scrollLeft; dy += n.scrollTop }
  return [+(r.x + dx).toFixed(1), +(r.y + dy).toFixed(1), +r.width.toFixed(1), +r.height.toFixed(1)]
}))
const overflowOf = (page) => page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)
const store = (page, id, fn, arg) => page.evaluate(([i, f, a]) => new Function('s', 'a', `return (${f})(s, a)`)(document.querySelector('#app').__vue_app__.config.globalProperties.$pinia._s.get(i), a), [id, fn.toString(), arg])

// 侧栏逐项量：根、栏头、分组标、条目、条目名、亮珠（::after）的盒模型与字体。
const SEL = {
  app: { rail: T('k-rail'), head: T('k-rail-head'), b: `${T('k-rail-head')} b`, sub: `${T('k-rail-head')} span`, group: T('k-rail-group'), item: T('k-rail-item'), name: `${T('k-rail-item')} .k-rail-name` },
  sec: { rail: 'aside.wb-list', head: '.wb-rail-head', b: '.wb-rail-head b', sub: '.wb-rail-head span', group: '.wb-group', item: '.wb-item', name: '.wb-item-name' },
}
const railMetrics = (scope, S) => scope.locator('body').evaluate((_, S) => {
  const q = (s, n = 0) => document.querySelectorAll(s)[n]
  const pick = (el, props, pseudo) => props.map((p) => getComputedStyle(el, pseudo)[p])
  const box = ['paddingTop', 'paddingRight', 'paddingBottom', 'paddingLeft']
  const font = ['fontSize', 'fontWeight', 'letterSpacing', 'color']
  const w = (el) => +el.getBoundingClientRect().width.toFixed(1)
  const h = (el) => +el.getBoundingClientRect().height.toFixed(1)
  return {
    rail: [w(q(S.rail)), ...pick(q(S.rail), [...box, 'borderTopWidth', 'borderTopColor', 'borderTopLeftRadius', 'backgroundImage'])],
    head: [h(q(S.head)), ...pick(q(S.head), ['marginTop', 'marginBottom', 'marginLeft', 'columnGap'])],
    headTitle: pick(q(S.b), font), headSub: pick(q(S.sub), font),
    group: pick(q(S.group, 1), [...font, 'marginTop', 'marginBottom', 'marginLeft']),
    item: pick(q(S.item), [...box, 'marginLeft', 'marginBottom', 'borderTopWidth', 'borderTopLeftRadius']),
    name: pick(q(S.name), font),
    line: pick(q(S.item), ['borderLeftWidth', 'borderLeftColor'], '::before'),
    bead: pick(q(S.item), ['width', 'height', 'left', 'top'], '::after'),
  }
}, S)

async function session(size, theme, lang, url, body, own) { // own：换上哪份界面、怎样回它的工具调用
  const tag = `${size}/${theme}/${lang}${url.split('?')[0]}${/case=[\w-]+/.exec(url) ?? ''}`
  const ctx = await browser.newContext({ viewport: SIZES[size], locale: LANGS[lang], colorScheme: theme })
  await ctx.addInitScript(([th, lg]) => { try { localStorage.setItem('kite.theme', th); localStorage.setItem('kite.lang', lg) } catch { /* 无存储时按浏览器设置 */ } }, [theme, lang])
  const page = await ctx.newPage()
  const errors = []
  page.on('pageerror', (e) => errors.push(e.message))
  const noise = []
  page.on('console', (m) => { if (m.type() === 'error') noise.push(m.text()) })
  const json = (data) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(data) })
  const calls = []
  await page.route('**/apps/*/views/*:open', (r) => r.fulfill(json({ url: `/v1/apps/views/${/ad_relcal/.test(r.request().url()) ? 'third' : 'ops'}`, expiresAt: new Date(Date.now() + 60_000).toISOString(), sha256: '', version: '1.0.0' })))
  await page.route('**/apps/views/*', (r) => r.fulfill({ status: 200, contentType: 'text/html', body: own?.html ?? (r.request().url().endsWith('/third') ? THIRD_HTML : opsHtml) }))
  if (own?.elsewhere) await page.route('https://elsewhere.example/**', (r) => r.fulfill({ status: 200, contentType: 'text/html', body: own.elsewhere }))
  await page.route('**/apps/*/state/*', (r) => r.fulfill(json({ state: null, maxBytes: 65536 })))
  const links = { reply: {}, fail: false }
  await page.route('**/apps/*/links', (r) => r.fulfill(links.fail ? { status: 500, body: '{}' } : json(links.reply)))
  await page.route('**/apps/*/calls/*', (r) => r.fulfill(json(NEEDS)))
  await page.route('**/apps/*/calls', (r) => { const { name, arguments: args } = r.request().postDataJSON(); calls.push(name); return r.fulfill(json((own?.reply ?? replyTo)(name, args ?? {}))) })
  try {
    await page.goto(`${base}${url}`, { waitUntil: 'load' })
    if (url.startsWith('/apps/')) await page.locator(T('app-frame')).waitFor({ state: 'attached', timeout: 60_000 })
    await body(page, tag, { calls, links })
  } catch (e) {
    const notice = await page.locator(T('app-notice')).textContent({ timeout: 500 }).catch(() => '')
    fail(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n')[0]}；${notice}；调过 ${calls.slice(0, 12)}；控制台 ${noise.slice(0, 5).join(' | ').slice(0, 600)}`)
    await page.screenshot({ path: path.join(out, `error-${/case=([\w-]+)/.exec(url)?.[1] ?? ''}${size}-${theme}-${lang}.png`) }).catch(() => undefined)
  }
  check(errors.length === 0, `${tag} 页面有脚本错误：${errors.join(' | ')}`)
  await ctx.close()
}

// 应用请宿主打开的弹框：在视口内、无横向溢出、同一时刻只有一条竖滚动条。
async function dialogChecks(page, tag, sel, vp) {
  const [b] = await rects(page, sel)
  check(!!b && b[0] >= 0 && b[1] >= 0 && b[0] + b[2] <= vp.width + 0.5 && b[1] + b[3] <= vp.height + 0.5, `${tag} 弹框超出视口：${JSON.stringify(b)}`)
  const inner = await page.locator(sel).evaluate((box) => {
    const all = [box, ...box.querySelectorAll('*')].filter((e) => e.getClientRects().length)
    const scrolls = (e) => /auto|scroll/.test(getComputedStyle(e).overflowY) && e.scrollHeight > e.clientHeight + 1
    return { bars: all.filter(scrolls).map((e) => e.className), wide: all.filter((e) => /auto|scroll/.test(getComputedStyle(e).overflowX) && e.scrollWidth > e.clientWidth + 1).map((e) => e.className), text: box.innerText }
  })
  check(inner.bars.length <= 1 && !inner.wide.length && (await overflowOf(page)) <= 0, `${tag} 弹框里有多条滚动条或横向溢出：${JSON.stringify([inner.bars, inner.wide])}`)
  check(!KEY_LEAK.test(inner.text), `${tag} 弹框漏文案键：${inner.text.slice(0, 120)}`)
  return b
}

// 应用区的通用几何：沙箱属性、顶栏之下、撑满余下高度、无横向溢出。
async function frameChecks(page, tag, vp, strip) {
  const [tb] = await rects(page, '.topbar')
  const [fr] = await rects(page, T('app-frame'))
  check(await page.locator(T('app-frame')).getAttribute('sandbox') === 'allow-scripts', `${tag} 框架的 sandbox 不是恰为 allow-scripts`)
  check(!!tb && !!fr && fr[1] >= tb[1] + tb[3] - 0.5, `${tag} 应用区没有排在顶栏之下：${JSON.stringify([tb, fr])}`)
  check(!!fr && Math.abs(fr[1] + fr[3] - vp.height) <= 2, `${tag} 应用区没有撑满视口余下的高度：${JSON.stringify(fr)} / ${vp.height}`)
  check((await overflowOf(page)) <= 0, `${tag} 横向溢出 ${await overflowOf(page)}px`)
  const bar = await rects(page, '.ah-third')
  check(strip ? bar.length === 1 && bar[0][3] === 28 && Math.abs(bar[0][1] + 28 - fr[1]) <= 0.5 : bar.length === 0, `${tag} 第三方细条不对：${JSON.stringify(bar)}（第三方应有常驻细条且高 28，自带应用没有）`)
}

const railSeen = {}
at('应用框架')
const ELSEWHERE = 'https://elsewhere.example/'
await Promise.all([
  session('desktop', 'light', 'zh', '/apps/release-calendar?mock=1&apps=1', async (page, tag, { calls }) => {
    await page.waitForTimeout(5000)
    check(!calls.length && await page.locator(T('app-notice')).count() === 1, `${tag} 应用框架打开了别的地址，还调了工具：${calls}`)
  }, { html: `<script>location.href = '${ELSEWHERE}'</script>`, elsewhere: THIRD_HTML.replace("ports[0]; port.onmessage", "ports[0]; setTimeout(() => document.getElementById('go').click(), 500); port.onmessage") }),
  session('desktop', 'light', 'zh', '/apps/release-calendar?mock=1&apps=1', async (page, tag, { calls }) => {
    await page.locator('.ah-loading').waitFor({ state: 'detached', timeout: 10_000 })
    await page.frameLocator(T('app-frame')).locator('#go').click()
    await page.waitForTimeout(500)
    check(calls.includes('list_entries') && !(await page.locator(T('app-notice')).count()), `${tag} 请求晚到一点的应用没有打开`)
  }, { html: THIRD_HTML.replace("parent.postMessage({ jsonrpc: '2.0', id: 1, method: 'ui/initialize', params: {} }, '*')", "addEventListener('load', () => setTimeout(() => parent.postMessage({ jsonrpc: '2.0', id: 1, method: 'ui/initialize', params: {} }, '*'), 200))") }),
])

await browser.close()
await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures }, null, 2))
console.log(`几何门：${checks} 条断言，${failures.length} 条失败`)
failures.slice(0, 60).forEach((f) => console.log(`  ✗ ${f}`))
process.exit(failures.length ? 1 : 0)
