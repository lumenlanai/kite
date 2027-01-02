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
// 发布：由 apps/release/sample.ts 按真实返回的样子作答，走三层页面与弹框，同样的检查；停下、恢复、提示出现前后卡片与历史各行不挪位。
// 顶部的提示浮在导航上：不挡点击，鼠标停在上面也到时间消失，前后顶栏与应用区不动。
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
const [opsHtml, deliveryHtml, releaseHtml] = await Promise.all([built('ops'), built('delivery'), built('release')])
if (!opsHtml || !deliveryHtml || !releaseHtml) { console.log('缺少 apps/ops、apps/delivery 或 apps/release 的 dist/index.html：先在 web/ 下运行 pnpm build:apps'); process.exit(1) }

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
  if (name === 'kite_get_ops_overview') return text({ connections: [CONN], entries: CATALOG })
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
  await page.route('**/apps/*/links*', (r) => r.fulfill(links.fail ? { status: 500, body: '{}' } : json(links.reply)))
  await page.route('**/apps/*/calls/*', (r) => r.fulfill(json(NEEDS)))
  await page.route('**/apps/*/calls', (r) => { const { name, arguments: args } = r.request().postDataJSON(); calls.push(name); return Promise.resolve((own?.reply ?? replyTo)(name, args ?? {}, page)).then((x) => r.fulfill(json(x))) })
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

// 应用 / 插件列表页的标题行：按钮与页签的字都是单行，控件不超出内容列，页面不横向溢出；
// 按钮组与标题同一行时靠右，换行后与标题左对齐；下面各行的「应用」小标完整显示。
async function headChecks(page, tag, width, name) {
  await page.setViewportSize({ width, height: page.viewportSize().height }).then(() => page.waitForTimeout(300))
  const bad = await page.locator('.pvo-head').evaluate((head) => {
    const col = head.getBoundingClientRect(), range = document.createRange()
    const folded = [...head.querySelectorAll('h2, button, .lb')].flatMap((e) => [...e.childNodes]).filter((n) => n.nodeType === 3 && n.data.trim() && (range.selectNodeContents(n), range.getClientRects().length !== 1))
    const out = [...head.querySelectorAll('button, [role="tablist"]')].filter((e) => { const b = e.getBoundingClientRect(); return b.left < col.left - 0.5 || b.right > col.right + 0.5 })
    const r = head.querySelector('.r').getBoundingClientRect(), wrapped = r.top >= head.querySelector('h2').getBoundingClientRect().bottom - 0.5
    const off = +(wrapped ? r.left - col.left : col.right - r.right).toFixed(1)
    const cut = [...document.querySelectorAll('.pvo-app')].filter((e) => e.getBoundingClientRect().right > e.parentElement.getBoundingClientRect().right + 0.5 || e.scrollWidth > e.clientWidth + 1)
    return { off, cut: cut.map((e) => e.parentElement.innerText), folded: folded.map((n) => n.data.trim()), out: out.map((e) => e.innerText) }
  })
  check(Math.abs(bad.off) <= 0.5 && !bad.cut.length && !bad.folded.length && !bad.out.length && (await overflowOf(page)) <= 0, `${tag} ${name} 标题行没对齐或有字折行、小标被截、控件超出内容列或页面横向溢出：${JSON.stringify(bad)}，页面溢出 ${await overflowOf(page)}px`)
  await page.screenshot({ path: path.join(out, `${name}.png`) })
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
for (const size of Object.keys(SIZES)) for (const [theme, lang] of COMBOS) {
  const vp = SIZES[size]
  // 没有允许查看：内容换成「去允许」；打开云鸢的权限弹框，页面不动。
  at(`没有允许查看 ${size}/${theme}/${lang}`)
  await session(size, theme, lang, '/apps/ops?mock=1&apps=1', async (page, tag) => {
    const F = page.frameLocator(T('app-frame'))
    await F.locator(T('ops-denied')).waitFor()
    const place = async () => [await rects(F, T('ops-page')), await rects(F, T('ops-denied')), await rects(F, T('ops-allow')), await rects(page, T('app-frame'))]
    const before = await place()
    const words = await F.locator(T('ops-page')).innerText()
    check(!KEY_LEAK.test(words) && /[一-鿿]/.test(words) === (lang === 'zh'), `${tag} 「没有允许查看」漏文案键或混语言：${words.slice(0, 120)}`)
    await page.screenshot({ path: path.join(out, `ops-denied-${size}-${theme}-${lang}.png`) })
    await F.locator(T('ops-allow')).click()
    await page.locator(T('app-permission-dialog')).waitFor()
    await page.waitForTimeout(400)
    await page.screenshot({ path: path.join(out, `ops-denied-ask-${size}-${theme}-${lang}.png`) })
    check(same(before, await place()) && (await overflowOf(page)) <= 0, `${tag} 打开权限弹框后页面位置变了，或横向溢出`)
  }, { reply: () => ({ status: 'failed', code: 'app_permission_required', result: { structuredContent: { permission: 'ops_view' } } }) })

  at(`运维应用 ${size}/${theme}/${lang}`)
  await session(size, theme, lang, '/apps/ops?mock=1&apps=1', async (page, tag) => {
    const F = page.frameLocator(T('app-frame'))
    await F.locator(`${T('k-rail-item')}[data-key="svc_cloud_a"]`).waitFor({ timeout: 60_000 })
    await frameChecks(page, tag, vp, false)
    // 顶栏有「运维」且在核心页之后；宽屏摆在顶栏上，窄屏收进「更多」
    const nav = await page.evaluate(() => {
      const app = document.querySelector('[data-testid="nav-app-ops"]')
      const core = document.querySelector('[data-testid="nav-authz"]')
      const more = document.querySelector('[data-testid="nav-more"]')
      return app && { after: !core || !!(core.compareDocumentPosition(app) & Node.DOCUMENT_POSITION_FOLLOWING), folded: app.classList.contains('nav-hidden'), more: !!more && more.getClientRects().length > 0 }
    })
    check(!!nav && nav.after, `${tag} 顶栏没有「运维」应用格，或不在核心页之后：${JSON.stringify(nav)}`)
    check(!nav || (size === 'desktop' ? !nav.folded : nav.folded && nav.more), `${tag} 「运维」的位置不对（宽屏应在顶栏上，窄屏应收进「更多」）：${JSON.stringify(nav)}`)
    const txt = (await F.locator(T('ops-page')).innerText()).replace(/\s+/g, ' ')
    check(!KEY_LEAK.test(txt) && (lang === 'zh' ? /[一-鿿]/.test(txt) : !/[一-鿿]/.test(txt)), `${tag} 应用里漏文案键或混语言：${txt.slice(0, 120)}`)
    await page.screenshot({ path: path.join(out, `ops-${size}-${theme}-${lang}.png`) })
    if (size === 'narrow') {
      // 窄屏：标题不竖排，左栏收成横条，主区里的卡片、标签与表格都不被底边截断。
      const layout = await F.locator('body').evaluate(() => {
        const box = (e) => { const b = e.getBoundingClientRect(); return { l: +b.left.toFixed(1), t: +b.top.toFixed(1), r: +b.right.toFixed(1), b: +b.bottom.toFixed(1), h: +b.height.toFixed(1), w: +b.width.toFixed(1) } }
        const title = document.querySelector('[data-testid="k-main-title"]')
        const range = document.createRange()
        range.selectNodeContents(title)
        const head = box(document.querySelector('[data-testid="k-main"] .k-main-head'))
        const whiteSpace = getComputedStyle(title).whiteSpace
        const actions = [...document.querySelectorAll('[data-testid="k-main"] .k-main-actions button, [data-testid="k-main"] .k-main-actions .k-tag')].map(box)
        return {
          title: box(title), titleLines: range.getClientRects().length,
          rail: box(document.querySelector('[data-testid="k-rail"]')),
          main: box(document.querySelector('[data-testid="k-main"]')),
          head, actions, whiteSpace,
          top: box(document.querySelector('.ops-top')), tabs: box(document.querySelector('[data-testid="k-tabs"]')),
          table: box(document.querySelector('[data-testid="k-table"]')),
        }
      })
      check(layout.title.h <= 30 && layout.title.w >= 18 && layout.titleLines === 1 && layout.whiteSpace === 'nowrap', `${tag} 窄屏标题被挤成竖排或可换行：${JSON.stringify([layout.title, layout.whiteSpace])}`)
      check(layout.rail.h <= 80, `${tag} 窄屏服务条占了太多高度：${layout.rail.h}`)
      check(layout.actions.length >= 1 && layout.actions.every((a) => a.l >= layout.head.l - 1 && a.r <= layout.head.r + 1 && a.t >= layout.head.t - 1 && a.b <= layout.head.b + 1), `${tag} 窄屏标题栏按钮被裁切：${JSON.stringify([layout.head, layout.actions])}`)
      check(layout.top.b <= layout.main.b + 1 && layout.tabs.b <= layout.main.b + 1 && layout.table.b <= layout.main.b + 1 && layout.table.h >= 80, `${tag} 窄屏主区内容被截断：${JSON.stringify(layout)}`)
      // 顶栏放不下时应用收进「更多」：打开菜单留一张图
      await page.locator(T('nav-more')).click()
      await page.locator('[role="menu"]').first().waitFor({ timeout: 5000 })
      await page.screenshot({ path: path.join(out, `more-${size}-${theme}-${lang}.png`) })
      await page.keyboard.press('Escape')
    }

    // 拒绝「操作运维服务」后点「添加服务」：说清缺哪项权限并给直达「改权限」的入口；提示是浮层，390 宽也完整可见、不挤动布局。
    await store(page, 'apps', (s) => { s.byInstall('ad_ops').plugin.permissions.app = [{ id: 'ops_view', state: 'allowed' }, { id: 'ops_act', state: 'denied' }] })
    const beforeMissing = async () => ({ page: await rects(F, T('ops-page')), main: await rects(F, T('k-main')), host: await rects(page, T('app-frame')) })
    const before = await beforeMissing()
    await F.locator(T('ops-add')).click()
    const missing = F.locator(T('k-toast')).last()
    await missing.waitFor({ timeout: 5000 })
    const missingText = (await missing.innerText()).replace(/\s+/g, ' ')
    check(missingText.includes(lang === 'zh' ? '缺少「操作运维服务」权限' : 'Missing the “Make changes in connected services” permission'), `${tag} 缺权限提示没写清缺哪项权限：${missingText}`)
    const actionLabel = (await F.locator(T('k-toast-act')).last().innerText()).trim()
    check(actionLabel === (lang === 'zh' ? '改权限' : 'Change permission'), `${tag} 缺权限提示没有直达「改权限」的入口：${actionLabel}`)
    const tip = await missing.evaluate((e) => { const b = e.getBoundingClientRect(); return { l: b.left, r: b.right, t: b.top, b: b.bottom } })
    const [[, , fw, fh]] = await rects(page, T('app-frame'))
    check(tip.l >= -1 && tip.r <= fw + 1 && tip.t >= -1 && tip.b <= fh + 1, `${tag} 缺权限提示超出应用可见区域：${JSON.stringify([tip, [fw, fh]])}`)
    await page.waitForTimeout(200)
    check(same(before, await beforeMissing()), `${tag} 缺权限提示出现后应用主体或宿主布局被挤动`)
    await page.screenshot({ path: path.join(out, `ops-missing-permission-${size}-${theme}-${lang}.png`) })
    await F.locator(T('k-toast-act')).last().click()
    await page.locator(T('app-permission-dialog')).waitFor({ timeout: 5000 })
    await page.waitForTimeout(250)
    await page.locator(T('app-permission-close')).click()
    await page.locator(T('app-permission-dialog')).waitFor({ state: 'detached', timeout: 5000 })
    await store(page, 'apps', (s) => { s.byInstall('ad_ops').plugin.permissions.app = [{ id: 'ops_view', state: 'allowed' }, { id: 'ops_act', state: 'allowed' }] })

    // 顶部的提示浮在导航上：被它盖住的地方点下去仍是导航；鼠标停在上面照样到时间消失；前后顶栏与应用区不动
    const bars = async () => [await rects(page, '.topbar'), await rects(page, T('app-frame'))]
    const barsBefore = await bars()
    await page.evaluate(async (m) => (await import('/src/composables/useToast.ts')).toastSuccess(m), lang === 'zh' ? '已经保存，马上就能在列表里看到这一项最新的内容' : 'Saved. The latest version of this item will show up in the list')
    await page.locator(T('toast')).waitFor({ timeout: 5000 })
    await page.waitForTimeout(400)
    const covered = await page.evaluate(() => {
      const a = document.querySelector('[data-testid="toast"]').getBoundingClientRect(), b = document.querySelector('.topbar').getBoundingClientRect()
      const x = a.left + a.width / 2, y = (Math.max(a.top, b.top) + Math.min(a.bottom, b.bottom)) / 2
      return { over: Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top), x, y, nav: !!document.elementFromPoint(x, y)?.closest('.topbar') }
    })
    check(covered.over > 4 && covered.nav, `${tag} 提示盖住了导航，点不到下面：${JSON.stringify(covered)}`)
    check(same(barsBefore, await bars()), `${tag} 提示出现后顶栏或应用区位置变了`)
    await page.screenshot({ path: path.join(out, `toast-${size}-${theme}-${lang}.png`) })
    await page.mouse.move(covered.x, covered.y)
    check(await page.locator(T('toast')).waitFor({ state: 'detached', timeout: 7000 }).then(() => true, () => false), `${tag} 鼠标停在提示上时它一直不消失`)

    if (size === 'desktop') railSeen[`${theme}-${lang}`] = await railMetrics(F, SEL.app)

    // 确认卡：先把一张运维确认卡放进宿主的决定列表（顶栏的「等你决定」随之出现，之后才量），再从应用里点「停止」
    await F.locator(`${T('k-rail-item')}[data-key="svc_cloud_a"]`).click()
    await F.locator(T('k-table-row')).first().waitFor()
    await store(page, 'decisions', (s) => {
      s.load = async () => {}
      s.items.push({ id: 'mx_gate', status: 'pending', kind: 'ops_call', question: '', asker: { kind: 'product', name: 'Ops' }, createdAt: new Date().toISOString(),
        opsCall: { callId: 'c_gate', serviceId: 'svc_cloud_a', serviceName: 'Cloud A', tool: 'cloud_a_stop_server', toolLabel: 'Stop', risk: 'cost', status: 'awaiting_confirmation', kind: 'call', who: { kind: 'app', name: 'ops', appName: 'Ops' }, createdAt: new Date().toISOString() } })
    })
    await page.waitForTimeout(600)
    const host = async () => ({ top: await rects(page, '.topbar'), frame: await rects(page, T('app-frame')) })
    const app = async () => ({ rows: await rects(F, T('k-table-row')), rail: await rects(F, T('k-rail-item')), page: await rects(F, T('ops-page')), bill: await rects(F, T('ops-billing')) })
    const [hostBefore, appBefore] = [await host(), await app()]
    await F.locator('[data-act="stop"]').first().click()
    await page.locator(T('app-confirm')).waitFor({ timeout: 10_000 })
    // 500 毫秒内点「同意」无效：卡还在，也没有发出确认请求
    const early = await page.evaluate(async () => {
      for (let i = 0; i < 300; i++) {
        const b = document.querySelector('[data-testid="ops-call-approve"]')
        const c = document.querySelector('.ac-card')
        if (b && c) { if (c.getAttribute('data-armed') !== 'false') return 'armed'; b.click(); return 'clicked' }
        await new Promise((r) => requestAnimationFrame(r))
      }
      return 'none'
    })
    check(early === 'clicked', `${tag} 没能在确认卡出现的 500 毫秒内点到「同意」（${early}）`)
    await page.waitForTimeout(150)
    const left = await store(page, 'decisions', (s) => s.items.find((d) => d.id === 'mx_gate')?.status)
    check((await page.locator(T('app-confirm')).count()) === 1 && left === 'pending', `${tag} 500 毫秒内点「同意」生效了：确认卡${await page.locator(T('app-confirm')).count() ? '在' : '没了'}，这件事的状态 ${left}`)
    check(same(hostBefore, await host()), `${tag} 确认卡出现后顶栏或应用区位置变了`)
    check(await page.locator(`${T('app-frame')}[inert]`).count() === 1, `${tag} 确认卡在时应用区没有设成不可操作`)
    await page.screenshot({ path: path.join(out, `confirm-${size}-${theme}-${lang}.png`) })
    await page.waitForTimeout(600)
    check(await page.locator('.ac-card[data-armed="true"]').count() === 1, `${tag} 500 毫秒后确认卡仍没有生效`)
    await page.locator(T('app-confirm-later')).click()
    await page.locator(T('app-confirm')).waitFor({ state: 'detached' })
    // 应用里弹出的提示（这一步留在「等你决定」）：浮层，前后顶栏、应用区与应用内主体都不动
    const toast = F.locator(T('k-toast')).first()
    await toast.waitFor({ timeout: 8000 })
    check(await toast.evaluate((e) => { for (let n = e; n; n = n.parentElement) if (getComputedStyle(n).position === 'fixed') return true; return false }), `${tag} 应用里的提示不是浮层`)
    await page.waitForTimeout(400)
    check(same(hostBefore, await host()), `${tag} 确认卡关闭、提示出现后顶栏或应用区位置变了`)
    const appAfter = await app()
    const moved = Object.keys(appBefore).filter((k) => !same(appBefore[k], appAfter[k]))
    check(!moved.length, `${tag} 应用里提示出现后主体位置变了（提示占了位）：${moved.map((k) => `${k} ${JSON.stringify(appBefore[k])} → ${JSON.stringify(appAfter[k])}`).join('；').slice(0, 600)}`)
    check(await page.locator(`${T('app-frame')}[inert]`).count() === 0, `${tag} 确认卡关闭后应用区仍不可操作`)

    // 主题：宿主切换后应用跟着变，底色与宿主一致（不闪白）
    const paper = () => page.evaluate(() => { const d = document.createElement('div'); d.style.background = 'var(--paper)'; document.body.appendChild(d); const c = getComputedStyle(d).backgroundColor; d.remove(); return c })
    const inner = () => F.locator('body').evaluate((b) => [document.documentElement.getAttribute('data-theme'), getComputedStyle(b).backgroundColor, document.documentElement.style.getPropertyValue('--color-background-primary')])
    const [was, wasPaper] = [await inner(), await paper()]
    check(was[0] === theme && was[1] === wasPaper, `${tag} 应用初始主题或底色与宿主不一致：${JSON.stringify([was, wasPaper])}`)
    const other = theme === 'dark' ? 'light' : 'dark'
    await store(page, 'theme', (s, to) => s.set(to), other)
    await F.locator(`html[data-theme="${other}"]`).waitFor({ state: 'attached', timeout: 8000 })
    const [now2, nowPaper] = [await inner(), await paper()]
    check(now2[1] === nowPaper && now2[1] !== was[1] && now2[2] !== was[2], `${tag} 切换主题后应用没有跟着变或底色与宿主不一致：${JSON.stringify([was, now2, nowPaper])}`)
    await page.screenshot({ path: path.join(out, `theme-${size}-${theme}-${lang}.png`) })
  })

  at(`第三方应用 ${size}/${theme}/${lang}`)
  await session(size, theme, lang, '/apps/release-calendar?mock=1&apps=1', async (page, tag, ctx) => {
    await page.locator(T('app-third-strip')).waitFor({ timeout: 30_000 })
    await page.frameLocator(T('app-frame')).locator('#go').waitFor({ timeout: 30_000 })
    await page.waitForTimeout(500)
    await frameChecks(page, tag, vp, true)
    check((await page.locator('.ah-loading').count()) === 0 && (await page.locator(T('app-notice')).count()) === 0, `${tag} 第三方应用没有完成握手（仍在读取或换成了说明页）`)
    await page.frameLocator(T('app-frame')).locator('#go').click()
    await page.waitForTimeout(500)
    check(ctx.calls.includes('list_entries'), `${tag} 第三方应用经端口发的工具调用没有送到：${ctx.calls}`)
    await page.screenshot({ path: path.join(out, `third-${size}-${theme}-${lang}.png`) })
    // 应用请宿主打开的三个弹框：关联对话（含选要求）、新建对话的预填、文件预览
    const ask = (params) => page.frameLocator(T('app-frame')).locator('body').evaluate((_, p) => window.ask(p), params)
    const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${size}-${theme}-${lang}.png`) })
    await store(page, 'apps', (s) => { s.load = async () => {}; s.byInstall('ad_relcal').plugin.permissions.app = [{ id: 'conversations', state: 'allowed' }] })
    const [first] = await store(page, 'fleet', (s) => s.sessions.filter((x) => (!x.kind || x.kind === 'agent') && !x.purpose && !x.operator).map((x) => x.id))
    ctx.links.reply = { sessions: [{ id: first, covers: ['R1'] }, { id: 's_no_longer_here' }] }
    const options = Array.from({ length: 32 }, (_, i) => ({ code: `R${i + 1}`, text: lang === 'zh' ? `第 ${i + 1} 条：导出时保留筛选条件与排序` : `No. ${i + 1}: keep filters and order when exporting` }))
    await ask({ target: 'link.pick', key: 'links:plan-1', options })
    await page.locator(T(`app-link-row-${first}`)).waitFor({ timeout: 15_000 })
    await page.waitForTimeout(400)
    const box = await dialogChecks(page, `${tag} 关联对话`, '.gm-box', vp)
    const layout = async () => [await rects(page, '.gm-box'), await rects(page, '.al-row'), await rects(page, '.gm-acts .wb-btn')]
    const before = await layout()
    await page.locator(`${T('app-link-row-s_no_longer_here')} input`).click()
    await shot('link')
    ctx.links.fail = true
    await page.locator(T('app-link-save')).click()
    await page.locator('.toast, [data-testid^="toast"]').first().waitFor({ timeout: 8000 })
    check(same(before, await layout()), `${tag} 勾选、保存失败的提示出现后弹框里的行挪动了`)
    await page.locator(T('toast')).first().waitFor({ state: 'detached', timeout: 10_000 })
    await page.locator(T(`app-link-covers-${first}`)).click()
    await page.locator(T('app-link-reqs')).waitFor()
    check(same(box, await dialogChecks(page, `${tag} 选要求`, '.gm-box', vp)), `${tag} 进入选要求后弹框大小变了`)
    check(await page.locator(`${T('app-link-reqs')} label`).evaluateAll((rows) => rows.length === 32 && rows.every((r) => r.children[1].getBoundingClientRect().left >= r.children[0].getBoundingClientRect().right)), `${tag} 选要求：文字没有排在复选框右边`)
    await shot('link-requirements')
    await page.keyboard.press('Escape')
    await page.keyboard.press('Escape')
    await page.locator('.gm-box').waitFor({ state: 'detached' })
    await ask({ target: 'session.new', prefill: options.slice(0, 6).map((o) => o.text).join('\n'), key: 'links:plan-1', role: 'requirement' })
    await page.locator(T('nwc-input')).waitFor({ timeout: 15_000 })
    await page.waitForTimeout(600)
    await dialogChecks(page, `${tag} 新建对话`, '.gm-box', vp)
    check(await page.locator(T('nwc-input')).evaluate((e) => e.scrollHeight <= e.clientHeight + 1), `${tag} 应用填的内容没有全部显示`)
    await shot('start')
    await page.locator(T('app-start-cancel')).click()
    await ask({ target: 'action.file', actionId: 't_qx', path: lang === 'zh' ? '启动步骤.md' : 'Start-up steps.md' })
    await page.locator(T('app-file-download')).waitFor({ timeout: 15_000 })
    await page.waitForTimeout(600)
    await dialogChecks(page, `${tag} 文件预览`, '.filepreview', vp)
    await shot('file')
  })

  // 应用与插件各占一栏：应用只在「应用」栏、行上带「应用」标；插件栏里不出现应用。
  for (const [tab, pre, name] of [['apps', 'apps', '应用'], ['plugins', 'plugins', '插件']]) {
    at(`设置 · ${name} ${size}/${theme}/${lang}`)
    await session(size, theme, lang, `/?settings=${tab}&mock=1&apps=1`, async (page, where) => {
      const tag = `${where} 设置 · ${name}`
      await page.waitForSelector(T(`${pre}-ready`), { state: 'attached', timeout: 60_000 })
      await page.locator(`${T(`${pre}-tabs`)} [role="tab"]`).nth(1).click()
      const group = page.locator(T(`${pre}-group-package`))
      await group.locator('.pvo-item').first().waitFor({ timeout: 10_000 })
      const rows = page.locator(`${T(`${pre}-column`)} .pvo-item.mine`)
      const [all, badged] = [await rows.count(), await rows.filter({ has: page.locator('.pvo-app') }).count()]
      check(tab === 'apps' ? all >= 1 && badged === all : all >= 1 && badged === 0, `${tag}「已下载」的分组或「应用」标不对：${all} 行里 ${badged} 行带标`)
      check((await page.locator(T(`${pre}-group-custom_tools`)).count()) === (tab === 'apps' ? 0 : 1), `${tag} 自建服务一节只该在插件栏`)
      const title = (await group.locator('h3 button > span').first().innerText()).trim()
      check(title === (tab === 'apps' ? (lang === 'zh' ? '应用' : 'Apps') : (lang === 'zh' ? '插件' : 'Plugins')), `${tag} 分节名不对：${title}`)
      await dialogChecks(page, tag, '.sd-pane', vp)
      const [col] = await rects(page, T(`${pre}-column`))
      const cards = await rects(page, `${T(`${pre}-column`)} .pvo-item`)
      check(cards.every((c) => c[0] >= col[0] - 0.5 && c[0] + c[2] <= col[0] + col[2] + 0.5), `${tag} 条目超出内容列：${JSON.stringify([col, cards])}`)
      await headChecks(page, tag, vp.width, `${tab}-${size}-${theme}-${lang}`)
      if (size === 'narrow') await headChecks(page, tag, 320, `${tab}-320-${theme}-${lang}`)
      if (size === 'narrow' && tab === 'apps') { await page.locator(T('apps-open-page')).click(); await page.locator(`${T('apps-hub-page')} .pvo-head`).waitFor(); for (const w of [320, 390]) await headChecks(page, tag, w, `apps-page-${w}-${theme}-${lang}`) }
    })
  }

  if (size === 'desktop') {
    at(`安全页侧栏 ${theme}/${lang}`)
    await session(size, theme, lang, '/trust?mock=1', async (page, tag) => {
      await page.locator(SEL.sec.rail).waitFor({ timeout: 60_000 })
      const sec = await railMetrics(page, SEL.sec)
      const app = railSeen[`${theme}-${lang}`]
      for (const key of Object.keys(sec)) check(!!app && near(app[key], sec[key]), `${tag} 运维左栏与安全页侧栏不一致（${key}）：${JSON.stringify(app?.[key])} ≠ ${JSON.stringify(sec[key])}`)
    })
  }
}

// 应用用到的插件与它的权限（预览场景 apps）：安装、停在半路、详情、没准备好、权限卡、停用与更新前的确认。
const FIXED = '.pdr-row, .apc-row, .wb-seg-opt, .apd-box, .apd-acts button, .otp-row, .wb-sec, .anr h1, .anr p, .dc-question, .pc-foot'
at('应用场景')
await Promise.all(Object.keys(SIZES).flatMap((size) => COMBOS.map(async ([theme, lang]) => { // 四组同时量，一组内逐个场景
  for (const [name, sel] of [['install', T('plugin-confirm-uses')], ['install-first', T('plugin-confirm-uses')], ['detail', T('plugin-detail-uses')], ['disable', T('plugin-used-by')], ['upgrade', T('plugin-diff')], ['blocked', T('app-not-ready')], ['card', '.apc-row'], ['dialog', '.apd-box[data-armed="true"]'], ['first', '.apd-box[data-armed="true"]'], ['kept', '.apd-box[data-armed="true"]'], ['policy', '.apd-box[data-armed="true"]'], ['policy-off', '[data-testid="toast"]']]) {
    await session(size, theme, lang, `/preview.html?scene=apps&case=${name}&lang=${lang}&theme=${theme}`, async (page, where) => {
      const tag = `${where} ${name}`
      await page.locator(sel).first().waitFor({ timeout: 60_000 })
      await page.waitForTimeout(500)
      const shot = (x = '') => page.screenshot({ path: path.join(out, `scene-${name}${x}-${size}-${theme}-${lang}.png`) })
      const fixed = () => rects(page, FIXED)
      await shot()
      if (name === 'card') { check(await page.locator('.pc-body').evaluate((b) => [...b.querySelectorAll('.apc-reach')].every((e) => e.getBoundingClientRect().bottom <= b.getBoundingClientRect().bottom)), `${tag} 不滚动就看不到内容会去哪里`); await page.locator('.apc-row').last().scrollIntoViewIfNeeded() }
      const before = await fixed()
      if (['install', 'card', 'dialog', 'first'].includes(name)) {
        for (const v of ['allow', 'deny']) { await page.locator(`.apc-row:nth-child(${v === 'allow' ? 1 : 2}) [data-v="${v}"]`).click(); await page.waitForTimeout(500) }
        check(same(before, await fixed()), `${tag} 逐项选择后有块挪了位`)
      }
      if (name === 'first') check((await page.locator(T('app-frame')).count()) === 0, `${tag} 还没选过权限就加载了应用`)
      if (name === 'kept') { // 关掉「查看」，「操作」一起关；重新打开「查看」，「操作」等人再选
        for (const v of ['deny', 'allow']) { await page.locator(`${T('app-permission-ops_view')} [data-v="${v}"]`).click(); await page.waitForTimeout(500) }
        check(same(before, await fixed()) && (await page.locator(`${T('app-permission-ops_act')} [data-v="deny"].on`).count()) === 1, `${tag} 「操作」自己恢复了，或有块挪了位`)
      }
      if (name === 'policy-off') {
        const [msg, go] = [(await rects(page, '.toast-msg'))[0], (await rects(page, '.toast-action'))[0]]
        const spill = await page.locator('.toast-msg').evaluate((e) => { const r = document.createRange(); r.selectNodeContents(e); return r.getBoundingClientRect().right })
        check(Math.max(msg[0] + msg[2], spill) <= go[0] + 0.5, `${tag} 提示的文字和按钮叠在一起`)
      }
      if (name === 'policy') {
        for (const r of ['write', 'cost', 'delete']) await page.locator(`${T(`ops-tier-${r}`)} [data-m="off"]`).click()
        check(same(before, await fixed()), `${tag} 改档位后有块挪了位`)
        await page.mouse.move(0, 0)
        const marks = await page.locator('.wb-seg-opt.on').evaluateAll((all) => all.map((e) => getComputedStyle(e).boxShadow))
        check(marks.length === 5 && marks.every((m) => / 0px 0px 0px 1px$/.test(m)), `${tag} 选中的档位没有框出来：${marks}`)
        await shot('-changed')
      }
      if (name === 'install') {
        await page.locator(T('plugin-install')).click()
        await page.locator('.pdr-row[data-run="running"]').waitFor({ timeout: 5000 })
        check(same(before, await fixed()), `${tag} 安装中有块挪了位`)
        await shot('-running')
        await page.locator('.pdr-row[data-run="failed"]').waitFor({ timeout: 15_000 })
        check(same(before, await fixed()), `${tag} 停下来后有块挪了位`)
        await shot('-failed')
      }
      if (name === 'disable') { await page.locator(T('plugin-more')).click(); await page.locator(T('plugin-disable')).click(); await page.locator(T('plugin-affected')).waitFor(); await page.waitForTimeout(500); await shot('-confirm') }
      check((await overflowOf(page)) <= 0, `${tag} 横向溢出`)
      const bad = await page.evaluate(() => [...document.querySelectorAll('.pdr button, .wb-seg-opt, .pc-foot button, .pf button, .pdr-r, .apd-acts button')].filter((e) => { const r = e.getBoundingClientRect(); return r.width && (e.scrollWidth > e.clientWidth + 1 || r.right > innerWidth + 0.5) }).map((e) => e.textContent))
      check(!bad.length, `${tag} 按钮被截断或伸出视口：${bad}`)
      const squeezed = await page.evaluate(() => [...document.querySelectorAll('.pf-msg, .apc-un, .pdh h2')].filter((e) => { const r = e.getBoundingClientRect(); return r.width && (e.scrollWidth > e.clientWidth + 1 || e.scrollHeight > e.clientHeight + 2 || r.height > 60 || r.right > e.parentElement.getBoundingClientRect().right + 0.5) }).map((e) => e.textContent))
      check(!squeezed.length, `${tag} 文字被截断或挤成竖排：${squeezed}`)
      const scrolls = await page.evaluate(() => [...document.querySelectorAll('.anr, .apd-box, .pc-body, .sp-scroll, .sd-pane')].filter((e) => ['auto', 'scroll'].includes(getComputedStyle(e).overflowY) && e.scrollHeight > e.clientHeight + 1).length)
      check(scrolls <= 1, `${tag} 同时有 ${scrolls} 条滚动条`)
      const words = (await page.locator('body').innerText()).replace(/Kite|Workstation|api\.planner\.example|Claude/g, '')
      check(!KEY_LEAK.test(words) && (lang === 'zh' || !/[一-鿿]/.test(words)), `${tag} 漏文案键或混语言`)
    })
  }
})))

// ── 产品交付 ──
const LONG = '跨团队结算与对账的导出要保留筛选条件、排序方式和当前页码，换语言之后也不能丢 KeepFiltersAndOrderingAcrossEveryExportedReport'
const ago = (days) => new Date(Date.now() - days * 86400_000).toISOString()
const list = (n, f) => Array.from({ length: n }, (_, i) => f(i))
const COUNTS = { running: 0, waiting: 0, stalled: 0, offline: 0, inactive: 0, blockedLanes: 0 }
const product = (over = {}) => ({ id: 'kite', name: '灵澜跨境结算与对账平台 Settlement Platform', robinProjectId: 'prj_1', flickerProject: 'kite', repo: 'acme/settlement-platform', candidatePattern: 'v*-rc*', releasePattern: 'v*', environmentUrl: 'https://test.example.com', ...over })
const settled = (id, v, status) => ({ id, name: `${v} · ${LONG}`, status, criteria: { total: 12, met: 7, handedOff: 2 } })
const round = (id, n) => ({ runId: id, buildDigest: 'c2', sourceCommit: 'c2', state: 'concluded', total: n, submitted: n, outstanding: 0, startedAt: ago(2), verdict: { verdict: 'failed', redlineBreached: true, failedItems: ['i0', 'i1', 'i2', 'i3'], breachedItems: ['i0'] },
  items: list(n, (i) => ({ itemId: `i${i}`, criterionId: `C${i + 1}`, statement: `${i + 1}. ${LONG}`, redline: i % 2 === 0, verifyStage: 'pre_release', status: i < 4 ? 'failed' : 'passed', evidenceCount: 3 })) })
const linkedWork = (args, full) => ({
  counts: full ? { ...COUNTS, running: 9, waiting: 3 } : COUNTS, unmatchedByRole: {}, attentionTotal: full ? 6 : 0, attentionMore: false, unavailableSources: [], observedAt: now(),
  attention: full ? list(6, (i) => ({ kind: 'todo', title: `${i + 1}. ${LONG}`, at: ago(1), actionId: `tk_${i}` })) : [],
  ...(args.view === 'sessions' ? { sessions: full ? list(24, (i) => ({ sessionId: `s${i}`, title: `${i + 1} ${LONG}`, agent: 'claude', machineName: '办公室里那台很长名字的工作站 workstation-very-long-name', roles: [['dev', 'plan', 'accept'][i % 3]], covers: [`C${i + 1}`], state: ['running', 'waiting', 'offline'][i % 3], since: ago(1), summary: LONG })) : [] } : {}),
  ...(args.view === 'covers' ? { covers: [], pulls: full ? list(8, (i) => ({ repo: 'acme/settlement-platform', number: i + 1, covers: [`C${i + 1}`] })) : [] } : {}),
  ...(args.view === 'cover' ? { lanes: full ? list(3, (i) => ({ actionId: 'tk_1', status: 'done', reportDoc: `报告/${i + 1} ${LONG}.md` })) : [] } : {}),
})
/** 产品交付调的工具，逐个回：full 是长名称的一套，其余是空的一套；over 换掉其中几项。 */
const deliveryReply = (full, over = {}) => (name, args) => {
  const all = {
    kite_get_app_data: () => ({ app: 'delivery', version: 1, values: { products: full ? [product(), product({ id: 'b', name: LONG.slice(0, 40), robinProjectId: 'prj_2' })] : [product({ name: 'Kite' })] }, links: { actions: full ? [{ id: 'tk_1' }] : [], sessions: [] } }),
    kite_get_linked_work: () => linkedWork(args, full),
    kite_read_conversation: () => ({ sessionId: args.sessionId, lastSeq: 9, items: list(9, (i) => ({ id: `${i}`, seq: i, kind: i % 2 ? 'action' : 'text', text: LONG, summary: { desc: LONG } })) }),
    kite_list_action_files: () => ({ folders: full ? list(3, (i) => ({ name: `${i + 1} ${LONG}`, path: `d${i}`, count: 120, bytes: 9e6 })) : [], files: full ? list(12, (i) => ({ name: `${i + 1} ${LONG}.md`, path: `f${i}.md`, bytes: 4096, updatedAt: ago(3), version: 1 })) : [] }),
    robin_list_projects: () => ({ items: full ? list(6, (i) => ({ project: { id: `prj_${i + 1}`, name: `${i + 1} ${LONG}`, repo: { owner: 'acme', name: 'settlement-platform' } } })) : [] }),
    robin_list_milestones: () => ({ items: full ? [...list(9, (i) => settled(`m${i}`, `v1.${i}`, i === 8 ? 'active' : i === 3 ? 'planned' : i === 4 ? 'suspended' : 'closed')), ...list(12, (i) => settled(`f${i}`, `v1.1.${i + 1}`, 'closed')), settled('m9', 'v1.9', 'planned'), settled('mx', 'v1.2', 'abandoned')] : [] }),
    robin_get_milestone: () => ({ goal: LONG.slice(0, 70), closeCriteria: list(24, (i) => ({ code: `C${i + 1}`, text: `${i + 1}. ${LONG}`, met: i < 9, confirmedAt: i < 9 ? ago(i) : undefined })) }),
    robin_list_plan_items: () => ({ items: full ? list(3, (i) => ({ id: `p${i}`, title: `${i + 1}. ${LONG}`, status: 'todo', acceptance: [{ text: LONG }], origin: { kind: 'xunzhi', ref: 'https://example.com/runs/run_1 old' } })) : [] }),
    flicker_list_projects: () => ({ projects: full ? list(6, (i) => ({ project: `p${i}`, projectName: `${i + 1} ${LONG}` })) : [] }),
    flicker_get_briefing: () => (full ? { milestone: 'ms_1', version: 'v1.8.0', plans: { draft: null, effective: { versionId: 'pv_1', state: 'effective', digest: 'd' } }, round: round('run_1', 24) } : { plans: {} }),
    flicker_get_round: () => round(args.runId, 24),
    flicker_list_rounds: () => ({ rounds: full ? list(14, (i) => round(`run_${i + 1}`, 24)) : [] }),
    flicker_get_plan: () => ({ entries: [] }),
    github_list_tags: () => (full ? [{ name: 'v1.8.0-rc2', sha: 'c2' }, { name: 'v1.8.0-rc1', sha: 'c1' }] : []),
    github_list_releases: () => (full && args.page === 1 ? [{ tag_name: 'v1.8.0-rc2', published_at: ago(1), prerelease: true }, ...[0, 1, 2, 5, 6, 7].map((i) => ({ tag_name: `v1.${i}.0`, published_at: ago(300 - i * 40) })), ...list(12, (i) => ({ tag_name: `v1.1.${i + 1}`, published_at: ago(250 - i) }))] : []),
    github_list_pull_requests: () => (full && args.page === 1 ? list(20, (i) => ({ number: i + 1, title: LONG, state: i % 2 ? 'open' : 'closed', merged_at: i % 2 ? null : ago(i), html_url: 'https://example.com', updated_at: ago(i) })) : []),
    github_get_release_by_tag: () => ({ assets: full ? list(14, (i) => ({ id: i, name: `settlement-platform_${LONG.slice(-48)}_${i}_linux_amd64.tar.gz`, size: 9e7, browser_download_url: 'https://example.com' })) : [] }),
    ...over,
  }
  return text(all[name]?.() ?? {})
}
/** 应用自己这一屏：open 时只看弹框里面。 */
const look = (F, open) => F.locator('body').evaluate((_, open) => {
  const root = document.querySelector(open ? '[data-testid="k-dialog"]' : '.delivery-root, .release-root')
  const css = (e) => getComputedStyle(e)
  const all = [...root.querySelectorAll('*')].filter((e) => e.getClientRects().length)
  const doc = document.scrollingElement
  const bars = [root, ...all].filter((e) => /auto|scroll/.test(css(e).overflowY) && e.scrollHeight > e.clientHeight + 1).map((e) => e.className)
  if (!open && doc.scrollHeight > innerHeight + 1 && !/hidden|clip/.test(css(doc).overflowY)) bars.push('html')
  // 每段文字露出来的那一块：被外层裁掉的不算
  const shown = (e) => {
    const range = document.createRange()
    const texts = [...e.childNodes].filter((n) => n.nodeType === 3 && n.nodeValue.trim())
    if (!texts.length) return null
    range.setStartBefore(texts[0]); range.setEndAfter(texts[texts.length - 1])
    const b = range.getBoundingClientRect(), box = { l: b.left, t: b.top, r: b.right, b: b.bottom }
    // 逐行、按字的高度算：行距和换行后空着的那一截不算压住
    const half = parseFloat(css(e).fontSize) / 2
    const lines = texts.flatMap((n) => { range.selectNodeContents(n); return [...range.getClientRects()] }).map((r) => ({ l: r.left, r: r.right, t: (r.top + r.bottom) / 2 - half, b: (r.top + r.bottom) / 2 + half }))
    for (let n = e; n && n !== document.documentElement; n = n.parentElement) {
      const s = css(n)
      if (s.opacity === '0' || s.visibility === 'hidden' || n.matches('.ro-year, .delivery-still, .delivery-ghost')) return null
      if (s.overflowX !== 'visible' || s.overflowY !== 'visible') { const c = n.getBoundingClientRect(); box.l = Math.max(box.l, c.left); box.t = Math.max(box.t, c.top); box.r = Math.min(box.r, c.right); box.b = Math.min(box.b, c.bottom) }
    }
    return box.r - box.l > 1 && box.b - box.t > 1 ? { e, box, layer: e.closest('[popover]'), lines: lines.map((r) => ({ l: Math.max(r.l, box.l), r: Math.min(r.r, box.r), t: Math.max(r.t, box.t), b: Math.min(r.b, box.b) })), text: e.textContent.trim().slice(0, 24) } : null
  }
  const words = all.map(shown).filter(Boolean)
  const over = []
  words.forEach((a, i) => words.slice(i + 1).forEach((b) => {
    if (a.e.contains(b.e) || b.e.contains(a.e) || a.layer !== b.layer) return // 展开的清单本来就盖在表单上
    if (a.lines.some((x) => b.lines.some((y) => Math.min(x.r, y.r) - Math.max(x.l, y.l) > 2 && Math.min(x.b, y.b) - Math.max(x.t, y.t) > 3))) over.push(`${a.text} ⨯ ${b.text}`)
  }))
  const r = root.getBoundingClientRect()
  return {
    wide: doc.scrollWidth - innerWidth, bars, over: over.slice(0, 6),
    out: words.filter((w) => w.box.l < -0.5 || w.box.r > innerWidth + 0.5).map((w) => w.text).slice(0, 6),
    cut: all.filter((e) => e.matches('button, .k-tag') && !e.closest('.ro, .dt') && e.scrollWidth > e.clientWidth + 1 && css(e).textOverflow !== 'ellipsis').map((e) => e.textContent.trim().slice(0, 24)).slice(0, 6),
    outside: open && (r.left < -0.5 || r.top < -0.5 || r.right > innerWidth + 0.5 || r.bottom > innerHeight + 0.5) ? [r.left, r.top, r.right, r.bottom, innerWidth, innerHeight] : null,
    leak: /\b(?:delivery|release|common)\.[a-z][A-Za-z]*(?:\.[A-Za-z0-9_]+)*\b/.exec(root.innerText)?.[0],
  }
}, open)
async function deliveryChecks(page, F, tag, name, open = false, app = 'delivery') {
  await F.locator('.delivery-bone').first().waitFor({ state: 'detached', timeout: 15_000 })
  await page.waitForTimeout(open ? 250 : 500)
  const x = await look(F, open)
  await page.screenshot({ path: path.join(out, `${app}-${name}-${tag.split('/').slice(0, 3).join('-')}.png`) })
  check(x.wide <= 0 && !x.out.length && (await overflowOf(page)) <= 0, `${tag} ${name} 横向溢出 ${x.wide}px，伸出去的：${x.out.join(' | ')}`)
  check(x.bars.length <= 1, `${tag} ${name} 同时有 ${x.bars.length} 条竖滚动条：${x.bars.join(' | ')}`)
  check(!x.over.length, `${tag} ${name} 文字互相压住：${x.over.join(' | ')}`)
  check(!x.cut.length, `${tag} ${name} 按钮或标签的字被截断：${x.cut.join(' | ')}`)
  check(!x.outside, `${tag} ${name} 弹框超出视口：${JSON.stringify(x.outside)}`)
  check(!x.leak, `${tag} ${name} 漏文案键：${x.leak}`)
}
const PLACES = { home: '', older: '/kite/v1.3.0', journey: '/kite/v1.8.0/journey', stop: '/kite/v1.8.0/journey/v1.1.0', sessions: '/kite/v1.8.0/sessions', session: '/kite/v1.8.0/sessions/s0', reqs: '/kite/v1.8.0/reqs', req: '/kite/v1.8.0/reqs/C1', fixes: '/kite/v1.8.0/reqs?view=fixes', output: '/kite/v1.8.0/output', packages: '/kite/v1.8.0/output?kind=packages', files: '/kite/v1.8.0/output?kind=files', accept: '/kite/v1.8.0/accept', history: '/kite/v1.8.0/accept?view=history', round: '/kite/v1.8.0/accept/run_2' }
const LAYER = { sessions: 'delivery-sessions', session: 'delivery-output', req: 'delivery-detail', round: 'delivery-layer' }
const APP = '/apps/release-calendar'
at('产品交付')
await Promise.all(Object.keys(SIZES).flatMap((size) => COMBOS.map(async ([theme, lang]) => {
  const run = (over, full, body) => session(size, theme, lang, `${APP}?mock=1&apps=1`, async (page, tag) => {
    const F = page.frameLocator(T('app-frame'))
    await F.locator(T('delivery-home')).waitFor({ timeout: 25_000 })
    await body(page, F, tag)
  }, { html: deliveryHtml, reply: deliveryReply(full, over) })
  const goto = (page, to) => page.evaluate((to) => document.querySelector('#app').__vue_app__.config.globalProperties.$router.push(to), `${APP}${to}${to.includes('?') ? '&' : '?'}mock=1&apps=1`)
  const close = async (F) => { await F.locator(T('k-dialog-close')).click(); await F.locator(T('k-dialog')).waitFor({ state: 'detached' }) }
  const menu = async (F, sel) => { await F.locator(T('delivery-menu')).click(); await F.locator(sel).click() }

  for (const full of [true, false]) await run({}, full, async (page, F, tag) => {
    const kind = full ? 'long' : 'empty'
    for (const [name, to] of Object.entries(PLACES)) {
      if (!full && ['older', 'stop', 'session', 'req', 'round'].includes(name)) continue // 空数据里没有这一条可以点进去
      if (name !== 'home') {
        await goto(page, full ? to : to.replace('/kite/v1.8.0', '/kite/-'))
        await F.locator(T(name === 'older' ? 'home-title' : name === 'journey' || name === 'stop' ? 'delivery-journey' : LAYER[name] ?? 'delivery-table')).first().waitFor({ timeout: 10_000 })
      }
      await deliveryChecks(page, F, tag, `${kind}-${name}`)
    }
    await goto(page, '')
    await F.locator(T('delivery-home')).waitFor()
    await menu(F, T('delivery-settings'))
    await deliveryChecks(page, F, tag, `${kind}-settings`, true)
    await F.locator(T('k-picker')).first().click()
    await deliveryChecks(page, F, tag, `${kind}-settings-pick`, true)
    await page.keyboard.press('Escape')
    if (await F.locator(T('k-dialog')).count()) await close(F)
    await menu(F, T('delivery-remove'))
    await deliveryChecks(page, F, tag, `${kind}-remove`, true)
    await close(F)
    if (size === 'desktop') await F.locator(T('delivery-add')).click()
    else await menu(F, '.delivery-menu .delivery-narrowonly >> nth=0')
    await deliveryChecks(page, F, tag, `${kind}-add`, true)
    await close(F)
    if (!full) return
    await F.locator(T('home-more')).click()
    await deliveryChecks(page, F, tag, 'waiting', true)
  })
  // 一个产品都没有；有没过的要记；只差候选版本；只差验收环境
  await run({ kite_get_app_data: () => ({ app: 'delivery', version: 1, values: {} }) }, false, (page, F, tag) => deliveryChecks(page, F, tag, 'none'))
  const one = { robin_list_milestones: () => ({ items: [settled('m8', 'v1.8', 'active')] }), robin_get_milestone: () => ({ closeCriteria: [{ code: 'C1', text: LONG, met: true, confirmedAt: ago(1) }] }) }
  const typed = { 'round:kite:v1.8.0': { candidate: 'v1.8.0-rc2', commit: 'c2' } }
  const only = (rest) => () => ({ app: 'delivery', version: 1, values: { products: [product({ repo: undefined, environmentUrl: undefined })], ...rest }, links: {} })
  for (const [name, over, full = false] of [
    ['fixes', { kite_get_linked_work: () => linkedWork({}, false), robin_list_plan_items: () => ({ items: [] }) }, true],
    ['candidate', { ...one, kite_get_app_data: only({}) }],
    ['environment', { ...one, kite_get_app_data: only(typed), flicker_get_briefing: () => ({ milestone: 'ms_1', version: 'v1.8.0', plans: { draft: null, effective: { versionId: 'pv_1', state: 'effective', digest: 'd' } } }) }],
  ]) await run(over, full, async (page, F, tag) => {
    // 填地址是旁边的次按钮，主按钮去「发布」；两个按钮并排也要放得下
    await F.locator(T('delivery-main')).waitFor()
    if (name === 'environment') await deliveryChecks(page, F, tag, 'environment-home')
    await F.locator(name === 'environment' ? '.dh-acts button >> nth=0' : T('delivery-main')).click()
    await F.locator(T('k-dialog')).waitFor({ timeout: 10_000 })
    await deliveryChecks(page, F, tag, name, true)
  })
})))

// ── 发布 ── 示例扮演云鸢作答：三层页面与弹框；停下、恢复与提示出现前后，卡片和历史各行都不挪位。
check(!releaseHtml.includes('示例产品'), '发布应用的正式产物里带着示例数据')
const releaseReply = (name, args, page) => page.evaluate(async ([name, args]) => (window.__sample ??= (await import('/apps/release/sample.ts')).sampleHost()).answer(name, args), [name, args])
at('发布')
await Promise.all(Object.keys(SIZES).flatMap((size) => COMBOS.map(([theme, lang]) => session(size, theme, lang, `${APP}?mock=1&apps=1`, async (page, tag) => {
  const F = page.frameLocator(T('app-frame'))
  const goto = async (to, sel) => {
    await page.evaluate((to) => document.querySelector('#app').__vue_app__.config.globalProperties.$router.push(to), `${APP}${to}${to.includes('?') ? '&' : '?'}mock=1&apps=1`)
    await F.locator(sel).first().waitFor({ timeout: 10_000 })
  }
  const checks = (name, open) => deliveryChecks(page, F, tag, name, open, 'release')
  const PARTS = '.rc, .rc > *, .rc-title, .rc-time, .rc-acts, .rc-link, .sb > i, .release-table, .release-table tr'
  const spots = () => rects(F, PARTS)
  await F.locator(T('release-products')).waitFor({ timeout: 25_000 })
  await checks('products')
  let first
  for (const name of ['running', 'step_failed', 'result_unknown', 'vendor_unreachable', 'maybeOn', 'cleanup_failed', 'open', 'awaiting_approval', 'three', 'succeeded', 'long']) {
    await goto(`/${name}`, `.rc[data-state]`)
    await F.locator(`${T('release-history')} tr`).first().waitFor()
    await checks(name)
    const [[card], [table]] = [await rects(F, '.rc'), await rects(F, '.release-table')]
    first ??= [card, table]
    check(near(first[0], card) && near(first[1], table), `${tag} ${name} 换了状态，卡片或历史挪了位：${JSON.stringify([first, card, table])}`)
  }
  await F.locator(T('release-bar')).hover()
  await F.locator('.sb-tip b').filter({ hasText: /检查|Check/ }).waitFor({ timeout: 10_000 })
  await page.screenshot({ path: path.join(out, `release-tip-${tag.split('/').slice(0, 3).join('-')}.png`) })
  check(await F.locator('.sb-tip').evaluate((e) => { const r = e.getBoundingClientRect(); return r.left >= 0 && r.right <= innerWidth }), `${tag} 步骤名超出了画面`)
  await goto('/example', '.rc >> nth=1')
  await F.locator(`${T('release-history')} tr`).first().waitFor()
  await checks('product')
  const before = await spots()
  const pause = F.locator('[data-act="pause"]'), stop = F.locator('[data-act="stop"]').first()
  const at0 = [await pause.boundingBox(), await stop.boundingBox()]
  await pause.click()
  await F.locator('[data-act="resume"]').waitFor()
  await checks('paused')
  check(same(before, await spots()), `${tag} 暂停后有行挪了位`)
  const moving = (nth) => F.locator('.rc').nth(nth).evaluate((e) => e.getAnimations({ subtree: true }).length)
  check(await moving(0) === 0 && await moving(1) > 0, `${tag} 暂停的那张卡还有东西在动，或进行中的那张没有动`)
  check(same(at0, [await F.locator('[data-act="resume"]').boundingBox(), await stop.boundingBox()]), `${tag} 暂停后按钮移位或变宽`)
  check(await F.locator('[data-start]:disabled').count() === 2, `${tag} 有一次在进行时还能再点开始`)
  await goto('/succeeded', '[data-start]:enabled')
  await F.locator('[data-start="release"]').click()
  await checks('start', true)
  await F.locator(T('release-version')).fill('0.0.0')
  // 弹框弹出时有缩放动画，停稳了再量
  await F.locator(T('k-dialog')).evaluate((e) => Promise.all(e.getAnimations().map((a) => a.finished)))
  const top = async () => (await F.locator(T('k-dialog')).boundingBox()).y
  const was = await top()
  await F.locator(T('release-next')).click()
  await F.locator(`${T('release-answer')} li`).first().waitFor()
  await checks('blocked', true)
  check(await top() === was, `${tag} 写出不能开始的原因后弹框顶边挪了位`)
  await F.locator(T('k-dialog-close')).click()
  await goto('/example/example-release', T('release-steplist'))
  await checks('run')
  await F.locator(T('release-content')).click()
  await F.locator('.release-content pre').first().waitFor({ timeout: 10_000 })
  await checks('content', true)
  await F.locator(T('k-dialog-close')).click()
  await F.locator('.release-back').click()
  await F.locator(T('release-history')).waitFor({ timeout: 10_000 })
  await goto('/example/example-release?step=online', '.release-line')
  await checks('output', true)
  const line = F.locator('.release-line').first(), text = await line.textContent()
  await F.locator(T('release-log')).evaluate((e) => { e.scrollTop = 0 })
  await F.locator('.release-line >> nth=79').waitFor({ timeout: 10_000 })
  const [log, kept] = [await F.locator(T('release-log')).boundingBox(), await F.locator('.release-line').filter({ hasText: text }).first().boundingBox()]
  check(kept.y >= log.y - 1 && kept.y < log.y + 60, `${tag} 往上取更早的输出后，正在看的那一行跳走了：${JSON.stringify([log, kept])}`)
}, { html: releaseHtml, reply: releaseReply }))))

// 应用框架只能打开应用自己的界面；请求比加载完成晚到一点的应用照常打开。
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

at('关掉「等你决定」接着点导航')
await session('desktop', 'light', 'zh', '/?mock=1', async (page, tag) => {
  await page.locator(T('topbar-waiting')).waitFor({ timeout: 60_000 })
  await store(page, 'session', (s) => { s.menuOf = () => null })
  const nav = page.locator(T('nav-authz')).first()
  const [to, spot] = [await nav.evaluate((e) => (e.closest('a') ?? e.querySelector('a')).getAttribute('href')), await nav.boundingBox()]
  await page.locator(T('topbar-waiting')).click()
  await page.locator(T('waiting-dialog')).waitFor({ timeout: 10_000 })
  await page.waitForTimeout(500)
  // 按坐标点：不等按钮「可点」，和人手一样
  await page.locator(T('waiting-dialog-close')).click()
  await page.mouse.click(spot.x + spot.width / 2, spot.y + spot.height / 2)
  await page.waitForTimeout(800)
  check(new URL(page.url()).pathname === to.split('?')[0], `${tag} 关掉「等你决定」后第一下点导航没有生效：还在 ${page.url()}，应到 ${to}`)
  check(await page.locator(T('waiting-dialog')).count() === 0, `${tag} 「等你决定」没有关掉`)
})

// 手机宽度的顶栏右侧：只有「等你决定」（有事才出现）、通知、设置；桌面宽度与团队版的整排不变。
const seen = (page, sel) => page.locator(sel).evaluateAll((els) => els.filter((e) => e.getClientRects().length).map((e) => {
  const r = e.getBoundingClientRect()
  return { id: e.dataset.testid || e.className, box: [r.x, r.y, r.width, r.height].map((n) => +n.toFixed(1)), cut: e.scrollWidth > e.clientWidth + 1 }
}))
const GEAR = 'settings-topbar-entry'
for (const theme of ['light', 'dark']) for (const lang of ['zh', 'en']) {
  at(`顶栏右侧 ${theme}/${lang}`)
  await session('narrow', theme, lang, '/?mock=1', async (page, name) => {
    await page.locator(T('nav-more')).or(page.locator(T('nav-actions'))).first().waitFor({ timeout: 60_000 })
    await page.locator(T('topbar-waiting')).waitFor({ state: 'attached', timeout: 20_000 })
    // 事项只由本脚本给：示例数据晚到的卡与菜单不再进来。
    const cards = await store(page, 'decisions', async (s) => { await s.load(); s.load = async () => {}; s.applyUpdate = () => {}; return JSON.parse(JSON.stringify(s.items)) })
    await store(page, 'session', (s) => { s.menuOf = () => null })
    const setWaiting = async (on) => {
      await store(page, 'decisions', (s, items) => { s.reset(); s.items = items }, on ? cards : [])
      await page.locator(T('topbar-waiting')).waitFor({ state: on ? 'attached' : 'detached', timeout: 8000 })
      await page.waitForTimeout(150)
    }
    const bar = async () => ({ right: await seen(page, '.top-right > *'), left: await seen(page, '.topbar > .brand, .nav-tabs > a, .nav-more-btn') })
    for (const width of [320, 360, 390, 430, 680]) {
      const tag = `${name} ${width}`
      await page.setViewportSize({ width, height: 844 })
      await setWaiting(false)
      const idle = await bar()
      await setWaiting(true)
      const busy = await bar()
      check(same(idle.right.map((x) => x.id), ['notify-bell', GEAR]) && same(busy.right.map((x) => x.id), ['topbar-waiting', 'notify-bell', GEAR]), `${tag} 右侧的入口不对：${JSON.stringify([idle.right, busy.right])}`)
      check(same(idle, { ...busy, right: busy.right.slice(1) }), `${tag} 「等你决定」出现前后别的按钮动了：${JSON.stringify([idle, busy])}`)
      const all = [...busy.left, ...busy.right]
      check(busy.right.every((x) => x.box[2] >= 40 && x.box[3] >= 40 && !x.cut) && all.every((x, i) => x.box[1] >= 0 && x.box[1] + x.box[3] <= 52 && x.box[0] + x.box[2] <= (all[i + 1]?.box[0] ?? width) + 0.5), `${tag} 按钮太小、折行、溢出或互相遮挡：${JSON.stringify(all)}`)
      check((await overflowOf(page)) <= 0, `${tag} 横向溢出 ${await overflowOf(page)}px`)
      await page.locator(T(GEAR)).click()
      await page.locator('.sd-dialog').waitFor({ timeout: 8000 })
      await page.locator(T('settings-close')).click()
      await page.locator('.sd-dialog').waitFor({ state: 'detached', timeout: 8000 })
      check(await page.evaluate(() => document.activeElement?.dataset.testid) === GEAR, `${tag} 关掉设置后焦点没有回到入口`)
      if (width === 390) await page.screenshot({ path: path.join(out, `topbar-${theme}-${lang}.png`) })
    }
    // 桌面宽度：整排都在，设置按钮还是原来的大小。
    for (const [width, gear] of [[681, [27, 31]], [1440, [33, 31]]]) {
      await page.setViewportSize({ width, height: 844 })
      await page.waitForTimeout(150)
      const { right } = await bar()
      check(same(right.find((x) => x.id === GEAR)?.box.slice(2), gear) && right.length >= 5, `${name} ${width} 桌面顶栏变了：${JSON.stringify(right)}`)
    }
    // 团队版窄屏：导航收起，右侧整排照旧留着，不套用上面那三个。
    const wide = (await bar()).right.length
    await page.evaluate(() => import('/src/kite-core/styles.ts').then((m) => m.loadTeamStyles()))
    await page.setViewportSize({ width: 390, height: 844 })
    await page.waitForTimeout(300)
    const team = await bar()
    check(team.right.length === wide && team.left.length === 1 && team.right.find((x) => x.id === GEAR).box[2] < 40, `${name} 团队版窄屏的顶栏变了：${JSON.stringify(team)}`)
  })
}

clearTimeout(watchdog)
await browser.close()
await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures }, null, 2))
console.log(`几何门：${checks} 条断言，${failures.length} 条失败`)
failures.slice(0, 60).forEach((f) => console.log(`  ✗ ${f}`))
process.exit(failures.length ? 1 : 0)
