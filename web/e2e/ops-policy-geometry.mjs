// 运维应用「权限」几何门：真浏览器里量连接弹框的凭据一行与权限弹框。
// 页面是 dev server 的 mock 环境（/apps/ops?mock=1&apps=1；应用界面取 apps/ops/dist/index.html（先 pnpm build:apps），应用的工具调用与连接弹框用的运维接口由本脚本拦截供数）。
// 用法：pnpm dev --host 127.0.0.1 --port 5763 --strictPort & ，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5763 GATE_OUT=<目录> node e2e/ops-policy-geometry.mjs
// 断言：权限弹框打开前后页面主体位置不变（浮层不占位）；保存后的提示是浮层、前后页面主体不动；费用与删除两组没有「直接执行」；
// 中英文不混语言、不漏文案键；连接弹框的凭据一行各态等高 62；权限一段 11 个选项都是可点的单选；无横向溢出。
// 1440 与 390 两档，浅色中文与深色英文各一。有断言失败时退出码为 1，失败清单与截图在 GATE_OUT。
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const base = (process.env.BASE_URL || 'http://127.0.0.1:5763').replace(/\/+$/, '')
const out = path.resolve(process.env.GATE_OUT || 'ops-policy-gate')
await mkdir(out, { recursive: true })
const opsHtml = await readFile(path.join(path.dirname(fileURLToPath(import.meta.url)), '../apps/ops/dist/index.html'), 'utf8').catch(() => '')
if (!opsHtml) { console.log('缺少 apps/ops/dist/index.html：先在 web/ 下运行 pnpm build:apps'); process.exit(1) }

const failures = []
let checks = 0
let stage = '启动'
const at = (s) => { stage = s; console.log(`· ${s}`) }
const check = (ok, msg) => (checks++, ok || failures.push(msg))
const same = (a, b) => JSON.stringify(a) === JSON.stringify(b)
const watchdog = setTimeout(async () => {
  console.log(`几何门超时：停在「${stage}」；已有 ${checks} 条断言，${failures.length} 条失败`)
  failures.slice(0, 60).forEach((f) => console.log(`  ✗ ${f}`))
  await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures, timeout: stage }, null, 2)).catch(() => undefined)
  process.exit(1)
}, 8 * 60_000)

const SIZES = { desktop: { width: 1440, height: 900 }, mid: { width: 700, height: 900 }, narrow: { width: 390, height: 844 } }
const COMBOS = [['light', 'zh'], ['dark', 'en']]
const LANGS = { zh: 'zh-CN', en: 'en-US' }
const T = (id) => `[data-testid="${id}"]`
const L = (zh, en) => ({ zh, en })
const money = (amountMinor) => ({ amountMinor, currency: 'CNY' })
const now = () => new Date().toISOString()

const TOOLS = [
  { name: 'list', label: L('查看', 'View'), risk: 'read' },
  { name: 'edit', label: L('修改', 'Edit'), risk: 'write' },
  { name: 'make', label: L('开服务器', 'Create'), risk: 'cost' },
  { name: 'rm', label: L('删除', 'Delete'), risk: 'delete' },
]
const CATALOG = [{ id: 'cloud_a', name: L('Cloud A', 'Cloud A'), blurb: L('', ''), source: 'kite', authKind: 'token', fields: [{ key: 'token', label: L('令牌', 'Token'), secret: true }], provides: ['billing', 'resources', 'activity'], tools: TOOLS, help: L('', '') }]
// 还没接入的一家：只在连接弹框那一段（地址带 cloudB=1，应用不认它）才出现在目录里，权限弹框那一段的页面不变
const CLOUD_B = { ...CATALOG[0], id: 'cloud_b', name: L('Cloud B', 'Cloud B') }
const ROWS = Array.from({ length: 12 }, (_, i) => ({ id: `i-${i}`, kind: 'server', name: `web-${i}`, state: 'running', region: 'cn-hangzhou', actions: ['stop'] }))
const POLICY = { read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' }
const CONN = {
  serviceId: 'svc_cloud_a', catalogId: 'cloud_a', name: 'Cloud A', account: 'acct', scope: 'user', health: 'ok', writeMode: 'direct', policyEditable: true, policy: POLICY,
  billing: { status: 'ok', balance: money(10000), monthToDate: money(2500), forecast: money(8000), lastMonth: money(7000), items: [], fetchedAt: now() },
  resources: { status: 'ok', total: ROWS.length, rows: ROWS, fetchedAt: now() },
}

const PLUGIN = { installId: 'ad_cloud_a', serviceId: 'svc_cloud_a', name: 'cloud_a', toolPrefix: 'cloud_a', kind: 'package', source: 'official', version: '1.0.0', cards: [{ id: 'o-servers', position: 'ops_connection', kind: 'metric', title: L('云服务器', 'Servers') }] }
const text = (data) => ({ status: 'done', result: { content: [{ type: 'text', text: JSON.stringify(data) }] } })
const replyTo = (name, query) => ({
  kite_get_ops_overview: { connections: [CONN], entries: query.includes('cloudB=1') ? [...CATALOG, CLOUD_B] : CATALOG },
  kite_list_ops_calls: { calls: [] }, kite_list_plugins: { plugins: [PLUGIN] }, kite_list_ops_resources: CONN.resources,
  kite_list_plugin_cards: [{ id: 'o-servers', status: 'ok', data: { value: 12, unit: L('台', '') } }],
}[name] ?? {})
const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
const KEY_LEAK = /\b(?:ops|common|decision|mcp|srv)\.[a-z][A-Za-z0-9]*(?:\.[A-Za-z0-9_]+)+\b/
const rects = (page, sel) => page.locator(sel).evaluateAll((els) => els.map((e) => { const r = e.getBoundingClientRect(); return [+(r.x + scrollX).toFixed(1), +(r.y + scrollY).toFixed(1), +r.width.toFixed(1), +r.height.toFixed(1)] }))
const heightOf = async (page, sel) => (await rects(page, sel))[0]?.[3]
const overflowOf = (page) => page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)

async function session(size, theme, lang, query, body, answer = (call) => replyTo(call.name, query)) {
  const tag = `${size}/${theme}/${lang}`
  const ctx = await browser.newContext({ viewport: SIZES[size], locale: LANGS[lang], colorScheme: theme })
  await ctx.addInitScript(([th, lg]) => { try { localStorage.setItem('kite.theme', th); localStorage.setItem('kite.lang', lg) } catch { /* 无存储时按浏览器设置 */ } }, [theme, lang])
  const page = await ctx.newPage()
  const errors = []
  page.on('pageerror', (e) => errors.push(e.message))
  const json = (data, status = 200) => ({ status, contentType: 'application/json', body: JSON.stringify(data) })
  await page.route('**/ops/catalog', (r) => r.fulfill(json({ entries: query.includes('cloudB=1') ? [...CATALOG, CLOUD_B] : CATALOG })))
  await page.route('**/apps/*/views/*:open', (r) => r.fulfill(json({ url: '/v1/apps/views/ops', expiresAt: new Date(Date.now() + 60_000).toISOString(), sha256: '', version: '1.0.0' })))
  await page.route('**/apps/views/*', (r) => r.fulfill({ status: 200, contentType: 'text/html', body: opsHtml }))
  await page.route('**/apps/*/state/*', (r) => r.fulfill(json({ state: null, maxBytes: 65536 })))
  await page.route('**/apps/*/calls', async (r) => { const got = await answer(r.request().postDataJSON()); return r.fulfill(json(got.status === 'failed' ? got : text(got))) })
  try {
    await page.goto(`${base}/apps/ops?mock=1&apps=1${query}`, { waitUntil: 'load' })
    await page.frameLocator(T('app-frame')).locator(T('ops-page')).waitFor({ timeout: 60_000 })
    await body(page, tag)
  } catch (e) {
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n')[0]}`)
    await page.screenshot({ path: path.join(out, `error-${size}-${theme}-${lang}.png`) }).catch(() => undefined)
  }
  check(errors.length === 0, `${tag} 页面有脚本错误：${errors.join(' | ')}`)
  await ctx.close()
}

for (const size of Object.keys(SIZES)) for (const [theme, lang] of COMBOS) {
  // 1) 权限弹框
  at(`权限弹框 ${size}/${theme}/${lang}`)
  await session(size, theme, lang, '', async (page, tag) => {
    const F = page.frameLocator(T('app-frame'))
    check((await overflowOf(page)) <= 0, `${tag} 运维页横向溢出 ${await overflowOf(page)}px`)
    await F.locator(`${T('k-rail-item')}[data-key="svc_cloud_a"]`).click()
    await F.locator(T('k-table-row')).first().waitFor()
    // 这一家的插件带的连接卡片读回来才算页面定型（示例里这一家带了卡片）；先等它，再量打开弹框前的位置
    await F.locator(T('plugin-cards')).waitFor({ timeout: 8000 })
    const main = async () => ({ rows: await rects(F, T('k-table-row')), bill: await rects(F, T('ops-billing')), rail: await rects(F, T('k-rail-item')), page: await rects(F, T('ops-page')), host: await rects(page, T('app-frame')) })
    const before = await main()
    await F.locator(T('ops-policy-open')).click()
    await page.locator(T('app-policy-dialog')).waitFor()
    await page.waitForTimeout(400)
    check(same(before, await main()), `${tag} 权限弹框打开后页面主体位置变了（浮层占了位）`)
    const dlg = (await page.locator(T('app-policy-dialog')).innerText()).replace(/\s+/g, ' ')
    const labels = (risk) => page.locator(`${T('app-policy-dialog')} ${T(`ops-tier-${risk}`)} [role="radio"]`).allInnerTexts()
    const direct = lang === 'zh' ? '直接执行' : 'Run'
    const [cost, del, write] = [await labels('cost'), await labels('delete'), await labels('write')]
    check(!cost.includes(direct) && !del.includes(direct) && write.includes(direct), `${tag} 档位选项不对：费用 ${cost}｜删除 ${del}｜写入 ${write}`)
    check(!KEY_LEAK.test(dlg), `${tag} 权限弹框漏出文案键：${dlg.slice(0, 160)}`)
    const mixed = lang === 'en' ? /[一-鿿]/.test(dlg) : /\b(?:Ask me|Don.t allow|Quote, then|List, then)\b/.test(dlg)
    check(!mixed, `${tag} 权限弹框混语言：${dlg.slice(0, 160)}`)
    await page.screenshot({ path: path.join(out, `policy-${size}-${theme}-${lang}.png`) })
    await page.locator(`${T('app-policy-dialog')} ${T('ops-tier-write')} [data-m="ask"]`).click()
    await page.locator(T('app-policy-save')).click()
    await page.locator(T('toast')).first().waitFor({ timeout: 8000 })
    await page.waitForTimeout(500)
    const floating = await page.locator(T('toast')).first().evaluate((e) => { for (let n = e; n; n = n.parentElement) if (getComputedStyle(n).position === 'fixed') return true; return false })
    check(floating, `${tag} 保存后的提示不是浮层（没有 fixed 定位的祖先）`)
    await page.locator(T('app-policy-dialog')).waitFor({ state: 'hidden', timeout: 8000 })
    check(same(before, await main()), `${tag} 保存提示出现后页面主体位置变了`)
    check(!KEY_LEAK.test((await F.locator(T('ops-page')).innerText()).replace(/\s+/g, ' ')), `${tag} 运维页漏出文案键`)
  })

  // 没有允许查看：内容换成「去允许」；打开云鸢的权限弹框，页面不动。
  at(`没有允许查看 ${size}/${theme}/${lang}`)
  await session(size, theme, lang, '', async (page, tag) => {
    const F = page.frameLocator(T('app-frame'))
    await F.locator(T('ops-denied')).waitFor()
    const place = async () => [await rects(F, T('ops-page')), await rects(F, T('ops-denied')), await rects(F, T('ops-allow')), await rects(page, T('app-frame'))]
    const before = await place()
    const words = await F.locator(T('ops-page')).innerText()
    check(!KEY_LEAK.test(words) && /[一-鿿]/.test(words) === (lang === 'zh'), `${tag} 「没有允许查看」漏文案键或混语言：${words.slice(0, 120)}`)
    await page.screenshot({ path: path.join(out, `denied-${size}-${theme}-${lang}.png`) })
    await F.locator(T('ops-allow')).click()
    await page.locator(T('app-permission-dialog')).waitFor()
    check(same(before, await place()) && (await overflowOf(page)) <= 0, `${tag} 打开权限弹框后页面位置变了，或横向溢出`)
  }, () => ({ status: 'failed', code: 'app_permission_required', result: { structuredContent: { permission: 'ops_view' } } }))

  // 各家还没回与回来之后：左栏各行与总览各格的位置、大小不变。
  at(`逐家到达 ${size}/${theme}/${lang}`)
  let arrive
  const arrived = new Promise((resolve) => { arrive = resolve })
  const second = { ...CONN, serviceId: 'svc_cloud_a2', name: 'Cloud A2' }
  const listed = [CONN, second].map((c) => ({ ...c, health: '', account: '', billing: undefined, resources: undefined, pending: true }))
  await session(size, theme, lang, '', async (page, tag) => {
    const F = page.frameLocator(T('app-frame'))
    await F.locator(T('ops-tile')).nth(1).waitFor()
    const rows = async () => ({ rail: await rects(F, T('k-rail-item')), tiles: await rects(F, T('ops-tile')) })
    const before = await rows()
    await page.screenshot({ path: path.join(out, `reading-${size}-${theme}-${lang}.png`) })
    arrive()
    await F.locator(T('ops-tile')).nth(1).locator('small').waitFor()
    await page.waitForTimeout(300)
    check(same(before, await rows()), `${tag} 各家数据到达后行的位置变了：${JSON.stringify([before, await rows()])}`)
  }, async (call) => {
    if (call.name !== 'kite_get_ops_overview') return replyTo(call.name, '')
    if (!call.arguments?.serviceId) return { connections: listed, entries: CATALOG }
    await arrived
    return { connections: [call.arguments.serviceId === second.serviceId ? second : CONN] }
  })

  // 2) 连接弹框：凭据一行各态等高 62，权限一段 11 个选项
  at(`凭据一行 ${size}/${theme}/${lang}`)
  const credRow = async (query, mark) => {
    let got = []
    await session(size, theme, lang, `${query}&cloudB=1`, async (page, tag) => {
      // 云版才有「从凭据保管里选」这一行：示例环境里能力位没问到时按没有，这里显式打开（与线上云版一致）。
      await page.evaluate(() => {
        const store = document.querySelector('#app')?.__vue_app__?.config.globalProperties.$pinia?._s.get('webCaps')
        if (store) store.mcpCredentialVault = true
      })
      // 页头「添加服务」改去插件页；连接弹框由「去连接」的地址（?connect=）打开（能力位打开之后再进）
      await page.evaluate(() => document.querySelector('#app').__vue_app__.config.globalProperties.$router.push({ path: '/apps/ops', query: { ...Object.fromEntries(new URLSearchParams(location.search)), connect: 'cloud_b' } }))
      const row = page.locator(T('ops-add-cred'))
      await row.waitFor({ timeout: 20_000 })
      if (mark) {
        await page.evaluate(() => {
          let c = document.querySelector('[data-testid="ops-add-cred"]').__vueParentComponent
          while (c && !('bindingId' in (c.setupState || {}))) c = c.parent
          if (c) c.setupState.bindingId = 'b_demo'
        })
      }
      await page.waitForTimeout(300)
      got = [await row.getAttribute('data-state'), await heightOf(page, T('ops-add-cred'))]
      if (!mark && query === '') {
        const radios = await page.locator(`${T('ops-tiers')} [role="radio"]`).count()
        check(radios >= 11, `${tag} 权限一段只有 ${radios} 个选项（应不少于 11）`)
        check((await overflowOf(page)) <= 0, `${tag} 连接弹框横向溢出 ${await overflowOf(page)}px`)
        await page.screenshot({ path: path.join(out, `add-${size}-${theme}-${lang}.png`) })
      }
    })
    return got
  }
  const none = await credRow('&mcpVault=empty', false)
  const matched = await credRow('', false)
  const picked = await credRow('', true)
  check([none, matched, picked].every((x) => x[1] === 62) && same([none[0], matched[0], picked[0]], ['none', 'matched', 'picked']), `${size}/${theme}/${lang} 凭据一行各态不是等高 62：${JSON.stringify([none, matched, picked])}`)
}

// 3) 顶栏：中等宽度（700）下，中英文、深浅色，右侧一排不超出视口、整页没有横向滚动。
for (const [theme, lang] of [['light', 'zh'], ['light', 'en'], ['dark', 'zh'], ['dark', 'en']]) {
  at(`顶栏 mid/${theme}/${lang}`)
  await session('mid', theme, lang, '', async (page, tag) => {
    const edge = await page.evaluate(() => { const el = document.querySelector('.top-right'); return el ? [el.getBoundingClientRect().right, window.innerWidth] : null })
    check(!!edge && edge[0] <= edge[1] + 0.5, `${tag} 顶栏右侧一排右缘 ${edge?.[0]?.toFixed?.(1)} 超出视口 ${edge?.[1]}`)
    check((await overflowOf(page)) <= 0, `${tag} 运维页横向溢出 ${await overflowOf(page)}px`)
  })
}

clearTimeout(watchdog)
await browser.close()
await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures }, null, 2))
console.log(`几何门：${checks} 条断言，${failures.length} 条失败`)
failures.slice(0, 60).forEach((f) => console.log(`  ✗ ${f}`))
process.exit(failures.length ? 1 : 0)
