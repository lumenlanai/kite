// 应用宿主几何门：真浏览器里量「应用页」（沙箱框架里的运维应用与一个第三方应用）。
// 页面是 dev server 的 mock 环境（/apps/ops?mock=1&apps=1、/apps/release-calendar?mock=1&apps=1；插件列表来自示例数据，
// 应用的界面票、界面 HTML、工具调用、私有状态由本脚本拦截供数）。运维应用的界面取 apps/ops/dist/index.html（先 pnpm build:apps）。
// 用法：pnpm dev --host 127.0.0.1 --port 5763 --strictPort & ，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5763 GATE_OUT=<目录> node e2e/app-host-geometry.mjs
// 断言：确认卡出现与关闭、应用里浮层提示出现前后顶栏、应用区与应用内主体位置不变；确认卡出现 500 毫秒内点「同意」无效；
// 运维左栏与「安全」页侧栏逐项一致；宿主切换主题后应用跟着变、底色与宿主一致；第三方应用常驻细条高 28、自带应用没有；
// 框架只给 allow-scripts；应用区撑满视口余下的高度；顶栏有「运维」且在核心页之后；无横向溢出、无脚本错误、无漏文案键、不混语言。
// 顶栏右侧：手机宽度只有「等你决定」、通知、设置，桌面宽度与团队版不变。
// 1440 与 390 两档，浅色中文与深色英文各一。有断言失败时退出码为 1，失败清单与截图在 GATE_OUT。
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const base = (process.env.BASE_URL || 'http://127.0.0.1:5763').replace(/\/+$/, '')
const out = path.resolve(process.env.GATE_OUT || 'app-host-gate')
await mkdir(out, { recursive: true })
const opsHtml = await readFile(path.join(path.dirname(fileURLToPath(import.meta.url)), '../apps/ops/dist/index.html'), 'utf8').catch(() => '')
if (!opsHtml) { console.log('缺少 apps/ops/dist/index.html：先在 web/ 下运行 pnpm build:apps'); process.exit(1) }

const failures = []
let checks = 0
let stage = '启动'
const at = (s) => { stage = s; console.log(`· ${s}`) }
const check = (ok, msg) => (checks++, ok || failures.push(msg))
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

async function session(size, theme, lang, url, body) {
  const tag = `${size}/${theme}/${lang}${url.split('?')[0]}${/case=[\w-]+/.exec(url) ?? ''}`
  const ctx = await browser.newContext({ viewport: SIZES[size], locale: LANGS[lang], colorScheme: theme })
  await ctx.addInitScript(([th, lg]) => { try { localStorage.setItem('kite.theme', th); localStorage.setItem('kite.lang', lg) } catch { /* 无存储时按浏览器设置 */ } }, [theme, lang])
  const page = await ctx.newPage()
  const errors = []
  page.on('pageerror', (e) => errors.push(e.message))
  const json = (data) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(data) })
  const calls = []
  await page.route('**/apps/*/views/*:open', (r) => r.fulfill(json({ url: `/v1/apps/views/${/ad_relcal/.test(r.request().url()) ? 'third' : 'ops'}`, expiresAt: new Date(Date.now() + 60_000).toISOString(), sha256: '', version: '1.0.0' })))
  await page.route('**/apps/views/*', (r) => r.fulfill({ status: 200, contentType: 'text/html', body: r.request().url().endsWith('/third') ? THIRD_HTML : opsHtml }))
  await page.route('**/apps/*/state/*', (r) => r.fulfill(json({ state: null, maxBytes: 65536 })))
  const links = { reply: {}, fail: false }
  await page.route('**/apps/*/links', (r) => r.fulfill(links.fail ? { status: 500, body: '{}' } : json(links.reply)))
  await page.route('**/apps/*/calls/*', (r) => r.fulfill(json(NEEDS)))
  await page.route('**/apps/*/calls', (r) => { const { name } = r.request().postDataJSON(); calls.push(name); return r.fulfill(json(replyTo(name))) })
  try {
    await page.goto(`${base}${url}`, { waitUntil: 'load' })
    if (url.startsWith('/apps/')) await page.locator(T('app-frame')).waitFor({ state: 'attached', timeout: 60_000 })
    await body(page, tag, { calls, links })
  } catch (e) {
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n')[0]}`)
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
for (const size of Object.keys(SIZES)) for (const [theme, lang] of COMBOS) {
  const vp = SIZES[size]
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
      // 顶栏放不下时应用收进「更多」：打开菜单留一张图
      await page.locator(T('nav-more')).click()
      await page.locator('[role="menu"]').first().waitFor({ timeout: 5000 })
      await page.screenshot({ path: path.join(out, `more-${size}-${theme}-${lang}.png`) })
      await page.keyboard.press('Escape')
    }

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

  at(`设置 · 插件 ${size}/${theme}/${lang}`)
  await session(size, theme, lang, '/?settings=plugins&mock=1&apps=1', async (page, tag) => {
    await page.waitForSelector(T('plugins-ready'), { state: 'attached', timeout: 60_000 })
    await page.locator(`${T('plugins-tabs')} [role="tab"]`).nth(1).click()
    await page.locator(T('plugins-group-app')).waitFor({ timeout: 10_000 })
    check((await page.locator(`${T('plugins-group-app')} .pvo-app`).count()) >= 1, `${tag} 「已下载」里应用单独一组、行上有「应用」标`)
    await page.screenshot({ path: path.join(out, `plugins-${size}-${theme}-${lang}.png`) })
  })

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
const FIXED = '.pdr-row, .apc-row, .wb-sec, .anr h1, .anr p, .dc-question, .pc-foot'
at('应用场景')
await Promise.all(Object.keys(SIZES).flatMap((size) => COMBOS.map(async ([theme, lang]) => { // 四组同时量，一组内逐个场景
  for (const [name, sel] of [['install', T('plugin-confirm-uses')], ['install-first', T('plugin-confirm-uses')], ['detail', T('plugin-detail-uses')], ['disable', T('plugin-used-by')], ['upgrade', T('plugin-diff')], ['blocked', T('app-not-ready')], ['card', '.apc-row'], ['dialog', '.apd-box[data-armed="true"]']]) {
    await session(size, theme, lang, `/preview.html?scene=apps&case=${name}&lang=${lang}&theme=${theme}`, async (page, where) => {
      const tag = `${where} ${name}`
      await page.locator(sel).first().waitFor({ timeout: 60_000 })
      await page.waitForTimeout(500)
      const shot = (x = '') => page.screenshot({ path: path.join(out, `scene-${name}${x}-${size}-${theme}-${lang}.png`) })
      const fixed = () => rects(page, FIXED)
      await shot()
      if (name === 'card') { check(await page.locator('.pc-body').evaluate((b) => [...b.querySelectorAll('.apc-reach')].every((e) => e.getBoundingClientRect().bottom <= b.getBoundingClientRect().bottom)), `${tag} 不滚动就看不到内容会去哪里`); await page.locator('.apc-row').last().scrollIntoViewIfNeeded() }
      const before = await fixed()
      if (['install', 'card', 'dialog'].includes(name)) {
        for (const v of ['allow', 'deny']) { await page.locator(`.apc-row:nth-child(${v === 'allow' ? 1 : 2}) [data-v="${v}"]`).click(); await page.waitForTimeout(500) }
        check(same(before, await fixed()), `${tag} 逐项选择后有块挪了位`)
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
      const bad = await page.evaluate(() => [...document.querySelectorAll('.pdr button, .apc-opt, .pc-foot button, .pf button, .pdr-r')].filter((e) => { const r = e.getBoundingClientRect(); return r.width && (e.scrollWidth > e.clientWidth + 1 || r.right > innerWidth + 0.5) }).map((e) => e.textContent))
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
