// 运维应用「权限」几何门：真浏览器里量连接弹框的凭据一行与权限弹框。
// 页面是 dev server 的 mock 环境（/apps/ops?mock=1&apps=1；应用界面取 apps/ops/dist/index.html（先 pnpm build:apps），应用的工具调用与连接弹框用的运维接口由本脚本拦截供数）。
// 用法：pnpm dev --host 127.0.0.1 --port 5763 --strictPort & ，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5763 GATE_OUT=<目录> node e2e/ops-policy-geometry.mjs
// 断言：权限弹框打开前后页面主体位置不变（浮层不占位）；保存后的提示是浮层、前后页面主体不动；费用与删除两组没有「直接执行」；
// 「查看其他地域」的四种状态之间标签行、表格、页脚与各行不动；中英文不混语言、不漏文案键；连接弹框的凭据一行各态等高 62；权限一段 11 个选项都是可点的单选；无横向溢出。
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
  await page.route('**/ops/catalog/cloud_b', (r) => r.fulfill(json({ ...CLOUD_B, version: '1.0.0', previewHash: 'ph_gate' })))
  await page.route('**/apps/*/views/*:open', (r) => r.fulfill(json({ url: '/v1/apps/views/ops', expiresAt: new Date(Date.now() + 60_000).toISOString(), sha256: '', version: '1.0.0' })))
  await page.route('**/apps/views/*', (r) => r.fulfill({ status: 200, contentType: 'text/html', body: opsHtml }))
  await page.route('**/apps/*/state/*', (r) => r.fulfill(json({ state: null, maxBytes: 65536 })))
  await page.route('**/apps/*/calls', async (r) => r.fulfill(json(text(await answer(r.request().postDataJSON())))))
  try {
    await page.goto(`${base}/apps/ops?mock=1&apps=1${query}`, { waitUntil: 'load' })
    await page.frameLocator(T('app-frame')).locator(T('ops-page')).waitFor({ timeout: 60_000 })
    await body(page, tag)
  } catch (e) {
    // 整段留下：点击超时的等待记录写着在等什么、被哪个元素挡住
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).replace(/\x1b\[[0-9;]*m/g, '')}`)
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
    // 更新时间不压住费用各格；它出现前后各格不动。
    const bill = () => F.locator(T('ops-billing')).evaluate((e) => [...e.querySelectorAll('.ops-fresh, .ops-kv span, .ops-kv b, .ops-items')].map((x) => { const r = x.getBoundingClientRect(); return { fresh: x.className === 'ops-fresh', at: [r.left, r.top, r.right, r.bottom].map((n) => Math.round(n)) } }))
    const cells = (all) => all.filter((x) => !x.fresh).map((x) => x.at.slice(0, 2))
    const shown = await bill()
    const fresh = shown.find((x) => x.fresh).at
    const hit = shown.filter((x) => !x.fresh && x.at[0] < fresh[2] && fresh[0] < x.at[2] && x.at[1] < fresh[3] && fresh[1] < x.at[3])
    check(fresh[2] > fresh[0] && !hit.length, `${tag} 更新时间压住了费用内容：${JSON.stringify([fresh, hit])}`)
    const said = await F.locator('.ops-fresh').evaluate((e) => { const was = e.textContent; e.textContent = ''; return was })
    check(same(cells(shown), cells(await bill())), `${tag} 更新时间出现前后费用各格换了位置`)
    await F.locator('.ops-fresh').evaluate((e, was) => { e.textContent = was }, said)
    const before = await main()
    await F.locator(T('ops-policy-open')).click()
    // 刚弹出的 500 毫秒内点选无效（防误点）：等它生效再量、再点
    await page.locator(`${T('app-policy-dialog')} [data-armed="true"]`).waitFor()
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

  // 查看其他地域：点之前、正在查看、没读到、没读全四态下，标签行、表格、页脚与各行的位置大小不变。
  at(`其他地域 ${size}/${theme}/${lang}`)
  let found
  const searching = new Promise((resolve) => { found = resolve })
  const area = (id, zh, over = {}) => ({ id, name: L(zh, id), status: 'ok', total: 0, kinds: [{ kind: 'server', status: 'ok', count: 0 }], ...over })
  const regionPage = (regions, rows = [], over = {}) => ({ status: 'ok', total: rows.length, rows, regions, kindOptions: ['server', 'disk', 'snapshot', 'ip', 'security_group', 'vpc'], fetchedAt: now(), ...over })
  const near = ROWS.slice(0, 3).map((r) => ({ ...r, region: 'North' }))
  await session(size, theme, lang, '', async (page, tag) => {
    const F = page.frameLocator(T('app-frame'))
    await F.locator(`${T('k-rail-item')}[data-key="svc_cloud_a"]`).click()
    await F.locator(T('plugin-cards')).waitFor({ timeout: 8000 })
    const foot = F.locator('.k-table-foot')
    const layout = async () => ({ tabs: await rects(F, `${T('k-tabs')}, .k-tab, ${T('ops-kind')}`), table: await rects(F, T('k-table')), foot: await rects(F, '.k-table-foot'), rows: await rects(F, T('k-table-row')) })
    let before
    const state = async (name, text) => {
      await foot.filter({ hasText: text }).waitFor({ timeout: 8000 })
      const now = await layout()
      before ??= now
      check(now.rows.length === 3 && now.foot[0]?.[3] === 41, `${tag} ${name}：应有 3 行、页脚高 41，实为 ${now.rows.length} 行、${now.foot[0]?.[3]}`)
      check(same(before, now), `${tag} ${name}：版面变了：${JSON.stringify([before, now])}`)
      const scrolls = await F.locator(T('ops-page')).evaluate((e) => [document.documentElement.scrollHeight - innerHeight, document.documentElement.scrollWidth - innerWidth, e.querySelector('.k-table-foot').scrollWidth - e.querySelector('.k-table-foot').clientWidth])
      check(scrolls.every((n) => n <= 0), `${tag} ${name}：整页或页脚溢出 ${scrolls}`)
      const words = (await F.locator(`${T('k-tabs')}, ${T('k-table')}`).allInnerTexts()).join(' ').replace(/\s+/g, ' ')
      check(!KEY_LEAK.test(words) && !(lang === 'en' && /[一-鿿]/.test(words)), `${tag} ${name}：漏出文案键或混语言：${words.slice(0, 200)}`)
      await page.screenshot({ path: path.join(out, `regions-${name}-${size}-${theme}-${lang}.png`) })
    }
    await state('before', lang === 'zh' ? '查看其他地域' : 'See other regions')
    await F.locator(T('ops-region-next')).click()
    await state('reading', lang === 'zh' ? '正在查看其他地域…' : 'Checking other regions…')
    found()
    await state('failed', lang === 'zh' ? '南区没读到' : 'South failed')
    await F.locator(T('ops-region-retry')).click()
    await state('partial', lang === 'zh' ? '南区没读全' : 'South incomplete')
    // 换到一个没有资源的种类：空态时页脚仍在原处。
    await F.locator(T('ops-kind')).selectOption('disk')
    await foot.filter({ hasText: lang === 'zh' ? '0 条' : '0 rows' }).waitFor({ timeout: 8000 })
    check(same(before.foot, await rects(F, '.k-table-foot')), `${tag} 空态时页脚换了位置：${JSON.stringify([before.foot, await rects(F, '.k-table-foot')])}`)
  }, async (call) => {
    const first = regionPage([area('North', '北区', { total: 3 })], near, { otherRegions: 'c0' })
    if (call.name === 'kite_get_ops_overview') return { connections: [{ ...CONN, resources: first }], entries: CATALOG }
    if (call.name !== 'kite_list_ops_resources') return replyTo(call.name, '')
    if (call.arguments?.kind) return regionPage([area('North', '北区')])
    if (call.arguments?.region) return regionPage([area('South', '南区', { status: 'unreachable', kinds: [{ kind: 'server', status: 'ok', count: 0 }, { kind: 'disk', status: 'unreachable' }] })])
    await searching
    return regionPage([area('South', '南区', { status: 'unreachable', kinds: undefined })])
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
