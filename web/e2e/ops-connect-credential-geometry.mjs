// 运维「添加服务」凭据一行与选择框的几何门（真浏览器）：
//   凭据一行在各状态下恒为 62px；读取失败 / 保管应用没响应的提示是浮层，提示出现与消失前后弹框各区块位置和高度不变；
//   嵌入框打不开时，退路替换的是框所在区域，高度不变；选择那一步弹框内只有一个滚动容器；底部按钮完整可见、能用键盘聚焦；
//   试连前后弹框各区块矩形不变，三类说明在原有结果区内出现。
//   凭据一行的说明中英文末行不只剩一个字。1280×720、390×844、844×390 三种视口，浅色中文与深色英文各一。
// 页面是 dev server 的 mock 环境（/apps/ops?mock=1&apps=1；运维应用的界面取 apps/ops/dist/index.html（先 pnpm build:apps），应用的工具调用、宿主弹框用的运维接口——目录、建待绑定连接与删除——和密钥保管应用的嵌入页由本脚本拦截供数）。
// 用法：pnpm dev --host 127.0.0.1 --port 5763 --strictPort & ，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5763 GATE_OUT=<目录> node e2e/ops-connect-credential-geometry.mjs
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const base = (process.env.BASE_URL || 'http://127.0.0.1:5763').replace(/\/+$/, '')
const out = path.resolve(process.env.GATE_OUT || 'ops-connect-credential-gate')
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
}, 10 * 60_000)

const SIZES = { desktop: { width: 1280, height: 720 }, phone: { width: 390, height: 844 }, landscape: { width: 844, height: 390 } }
// 嵌入框的高度取密钥保管应用选择面板的实际高度：高视口 478，横屏手机 286。
const FRAME_H = { desktop: 478, phone: 478, landscape: 286 }
const COMBOS = [['light', 'zh'], ['dark', 'en']]
const LANGS = { zh: 'zh-CN', en: 'en-US' }
const KEYTAIL = 'http://127.0.0.1:5769'
const T = (id) => `[data-testid="${id}"]`
const L = (zh, en) => ({ zh, en })
const CATALOG = [{ id: 'cloud_a', name: L('Cloud A', 'Cloud A'), blurb: L('', ''), source: 'kite', authKind: 'token', fields: [{ key: 'token', label: L('令牌', 'Token'), secret: true }], provides: ['activity'], tools: [{ name: 'list', label: L('查看', 'View'), risk: 'read' }], help: L('', '') }]

const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
const rects = (page, sel) => page.locator(sel).evaluateAll((els) => els.map((e) => { const r = e.getBoundingClientRect(); return [+(r.x + scrollX).toFixed(1), +(r.y + scrollY).toFixed(1), +r.width.toFixed(1), +r.height.toFixed(1)] }))
const heightOf = async (page, sel) => (await rects(page, sel))[0]?.[3]

// 嵌入页桩：握手后上报高度；点「允许」发 bound；mode=dead 时只上报高度、不握手（模拟打不开）。
const stubHtml = (h, mode) => `<!doctype html><meta charset="utf-8"><body style="margin:0"><div style="height:${h}px;box-sizing:border-box;display:flex;align-items:flex-end;justify-content:flex-end;padding:8px">
<button id="allow" style="min-height:36px">allow</button></div>
<script>
const ch = new URLSearchParams(location.hash.slice(1)).get('ch')
const send = (m) => parent.postMessage({ v: 1, ch, ...m }, '*')
addEventListener('message', (e) => { if (e.data && e.data.type === 'init') { if (${mode === 'dead' ? 'false' : 'true'}) send({ type: 'ready' }); send({ type: 'size', height: ${h} }) } })
document.getElementById('allow').onclick = () => send({ type: 'result', outcome: 'bound', bindingId: 'mb_gateAbcdef0123', credentialId: 'c_gate' })
</script>`

async function session(size, theme, lang, query, frameMode, body) {
  const tag = `${size}/${theme}/${lang}${query}`
  const ctx = await browser.newContext({ viewport: SIZES[size], locale: LANGS[lang], colorScheme: theme })
  await ctx.addInitScript(([th, lg, kt]) => {
    try { localStorage.setItem('kite.theme', th); localStorage.setItem('kite.lang', lg) } catch { /* 无存储时按浏览器设置 */ }
    window.__KITE_RUNTIME__ = { ...(window.__KITE_RUNTIME__ || {}), ecoUrls: { keytail: kt } }
  }, [theme, lang, KEYTAIL])
  const page = await ctx.newPage()
  const errors = []
  page.on('pageerror', (e) => errors.push(e.message))
  const json = (data) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(data) })
  await page.route('**/ops/catalog', (r) => r.fulfill(json({ entries: CATALOG.map(({ id, name, blurb, source }) => ({ id, name, blurb, source })) })))
  await page.route('**/ops/catalog/cloud_a*', (r) => r.fulfill(json({ ...CATALOG[0], version: '1.0.0', previewHash: 'ph_gate' })))
  await page.route('**/apps/*/views/*:open', (r) => r.fulfill(json({ url: '/v1/apps/views/ops', expiresAt: new Date(Date.now() + 60_000).toISOString(), sha256: '', version: '1.0.0' })))
  await page.route('**/apps/views/*', (r) => r.fulfill({ status: 200, contentType: 'text/html', body: opsHtml }))
  await page.route('**/apps/*/state/*', (r) => r.fulfill(json({ state: null, maxBytes: 65536 })))
  const replies = { kite_get_ops_overview: { connections: [] }, kite_list_ops_calls: { calls: [] }, kite_list_plugins: { plugins: [] } }
  await page.route('**/apps/*/calls', (r) => r.fulfill(json({ status: 'done', result: { content: [{ type: 'text', text: JSON.stringify(replies[r.request().postDataJSON().name] ?? {}) }] } })))
  await page.route('**/ops/overview**', (r) => r.fulfill(json({ connections: [] })))
  // 点「选择 / 新建」时弹框先建一条待绑定的连接（POST /ops/connections），关框时删掉它（DELETE /ops/connections/:id）。
  await page.route((u) => /\/ops\/connections(\/[^/:]+(?::activate)?)?$/.test(u.pathname), (r) => {
    const m = r.request().method()
    if (m === 'POST') return r.fulfill(json({ serviceId: 'svc_gate_pending' }))
    if (m === 'DELETE') return r.fulfill({ status: 204, body: '' })
    return r.fallback()
  })
  await page.route(`${KEYTAIL}/**`, (r) => r.fulfill({ status: 200, contentType: 'text/html', body: stubHtml(FRAME_H[size], frameMode) }))
  try {
    await page.goto(`${base}/apps/ops?mock=1&apps=1${query}`, { waitUntil: 'load' })
    const app = page.frameLocator(T('app-frame'))
    await app.locator(T('ops-page')).waitFor({ timeout: 60_000 })
    await page.evaluate(() => {
      const store = document.querySelector('#app')?.__vue_app__?.config.globalProperties.$pinia?._s.get('webCaps')
      if (store) store.mcpCredentialVault = true
    })
    // 空态只有「添加服务」；弹框先出、框内取列表，选第一家到填凭据那一步
    await app.locator(T('ops-empty-add')).click()
    await page.locator(T('ops-cat-option')).first().click()
    await page.locator(T('ops-add-cred')).waitFor({ timeout: 20_000 })
    await body(page, tag)
  } catch (e) {
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n')[0]}`)
    await page.screenshot({ path: path.join(out, `error-${size}-${theme}-${lang}.png`) }).catch(() => undefined)
  }
  check(errors.length === 0, `${tag} 页面有脚本错误：${errors.join(' | ')}`)
  await ctx.close()
}

// 凭据一行说明文字的行数与末行宽度：多行时末行宽度不到一个字号的两倍就算只剩一两个字。
const lastLine = (page) => page.evaluate(() => {
  const el = document.querySelector('[data-testid="ops-add-cred"] .acd-credtxt > span:last-child')
  if (!el) return null
  const range = document.createRange()
  range.selectNodeContents(el)
  const lines = new Map()
  for (const r of range.getClientRects()) lines.set(Math.round(r.top), Math.max(lines.get(Math.round(r.top)) ?? 0, r.right) - 0)
  const rows = [...range.getClientRects()].reduce((m, r) => { const k = Math.round(r.top); const cur = m.get(k) ?? [r.left, r.right]; m.set(k, [Math.min(cur[0], r.left), Math.max(cur[1], r.right)]); return m }, new Map())
  const sorted = [...rows.entries()].sort((a, b) => a[0] - b[0]).map(([, v]) => v[1] - v[0])
  return { lines: sorted.length, lastWidth: sorted.at(-1) ?? 0, font: parseFloat(getComputedStyle(el).fontSize) }
})

const STATES = [['matched', ''], ['none', '&mockOpsCreds=none'], ['untagged', '&mockOpsCreds=untagged'], ['failed', '&mockOpsCreds=fail'], ['notConnected', '&mockOpsCreds=unconnected'], ['generic', '&mockOpsCreds=unsupported']]

for (const size of Object.keys(SIZES)) for (const [theme, lang] of COMBOS) {
  // 1) 各状态：凭据一行恒为 62，说明末行不孤字
  at(`凭据一行各态 ${size}/${theme}/${lang}`)
  for (const [state, query] of STATES) {
    await session(size, theme, lang, query, 'ok', async (page, tag) => {
      await page.waitForTimeout(300)
      const row = page.locator(T('ops-add-cred'))
      check((await row.getAttribute('data-state')) === state, `${tag} 状态应为 ${state}，实际 ${await row.getAttribute('data-state')}`)
      check((await heightOf(page, T('ops-add-cred'))) === 62, `${tag} 凭据一行高 ${await heightOf(page, T('ops-add-cred'))}，应恒为 62`)
      const ll = await lastLine(page)
      if (ll && ll.lines > 1) check(ll.lastWidth >= ll.font * 2, `${tag} 说明末行只剩 ${(ll.lastWidth / ll.font).toFixed(1)} 个字宽`)
      check(!(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)), `${tag} 横向溢出`)

      if (state === 'failed') {
        // 提示是浮层：出现与消失前后，弹框各区块位置和高度不变。
        const blocks = () => rects(page, '.acd-form > section, [data-testid="ops-add-cred"]')
        const withToast = await blocks()
        const toast = page.locator(T('toast')).first()
        check(await toast.count() > 0, `${tag} 读取失败没有浮层提示`)
        if (await toast.count()) {
          const floating = await toast.evaluate((e) => { for (let n = e; n; n = n.parentElement) if (getComputedStyle(n).position === 'fixed') return true; return false })
          check(floating, `${tag} 读取失败的提示不是浮层`)
          await toast.waitFor({ state: 'hidden', timeout: 15_000 }).catch(() => undefined)
          check(same(withToast, await blocks()), `${tag} 提示消失前后弹框各区块位置或高度变了`)
        }
      }
    })
  }

  // 2) 选择那一步：单一滚动容器、底部按钮可见可聚焦、选好后回到弹框一行不变高
  at(`选择那一步 ${size}/${theme}/${lang}`)
  await session(size, theme, lang, '', 'ok', async (page, tag) => {
    await page.locator(T('ops-add-vault')).click()
    const frame = page.frameLocator('iframe:not([data-testid="app-frame"])')
    await frame.locator('#allow').waitFor({ timeout: 20_000 })
    await page.waitForTimeout(400)
    const dlg = T('ops-add-vault-dialog')
    const vp = SIZES[size]
    const dbox = (await rects(page, dlg))[0]
    check(!!dbox && dbox[1] >= 0 && dbox[1] + dbox[3] <= vp.height + 0.5, `${tag} 选择弹框超出视口：${JSON.stringify(dbox)}`)
    const scrollers = await page.evaluate((sel) => [...document.querySelector(sel).querySelectorAll('*')].concat(document.querySelector(sel)).filter((e) => { const o = getComputedStyle(e).overflowY; return (o === 'auto' || o === 'scroll') && e.scrollHeight > e.clientHeight + 1 }).length, dlg)
    check(scrollers === 0, `${tag} 选择那一步弹框内有 ${scrollers} 个出现了滚动条的容器（外层应不滚动，框内自己滚）`)
    check((await page.locator(`${dlg} .acd-body`).evaluate((e) => getComputedStyle(e).overflowY)) === 'hidden', `${tag} 选择那一步外层 .acd-body 不是 overflow:hidden`)
    const btn = await frame.locator('#allow').boundingBox()
    check(!!btn && btn.y >= 0 && btn.y + btn.height <= vp.height + 0.5 && btn.y + btn.height <= dbox[1] + dbox[3] + 0.5, `${tag} 框里的底部按钮没有完整可见：${JSON.stringify(btn)}`)
    await frame.locator('#allow').focus()
    const focused = await page.frames().find((f) => f.url().startsWith(KEYTAIL))?.evaluate(() => document.activeElement?.id)
    check(focused === 'allow', `${tag} 框里的底部按钮不能被键盘聚焦`)
    await page.screenshot({ path: path.join(out, `choose-${size}-${theme}-${lang}.png`) })

    await frame.locator('#allow').click()
    await page.locator(`${T('ops-add-cred')}[data-state="picked"]`).waitFor({ timeout: 10_000 })
    check((await heightOf(page, T('ops-add-cred'))) === 62, `${tag} 选好后凭据一行高 ${await heightOf(page, T('ops-add-cred'))}，应恒为 62`)
    await page.screenshot({ path: path.join(out, `picked-${size}-${theme}-${lang}.png`) })
  })

  // 选中的一项读不到：说明与「再试一次」替换正文，弹框不变形；提交后被告知有变化：提示是浮层，各区块不动
  at(`读不到与有变化 ${size}/${theme}/${lang}`)
  await session(size, theme, lang, '', 'ok', async (page, tag) => {
    const shell = () => rects(page, '.acd, .acd-h, .acd-body, .acd-f')
    const blocks = () => rects(page, '.acd, .acd-form > section, [data-testid="ops-add-cred"]')
    const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${size}-${theme}-${lang}.png`) })
    const [ready, form] = [await shell(), await blocks()]
    await page.locator(T('ops-add-back')).click()
    await shot('list')
    const down = (r) => r.fulfill({ status: 503, json: { code: 'plugin_unavailable' } })
    await page.route('**/ops/catalog/cloud_a*', down)
    await page.locator(T('ops-cat-option')).first().click()
    await page.locator(`${T('ops-add-entry')}[data-state="failed"]`).waitFor()
    check(same(ready, await shell()), `${tag} 读不到时弹框各部分位置或尺寸变了`)
    await shot('entry-failed')
    await page.unroute('**/ops/catalog/cloud_a*', down)
    await page.locator(T('ops-add-entry-retry')).click()
    await page.locator(`${T('ops-add-cred')}[data-state="matched"]`).waitFor()
    await page.route('**/ops/connections', (r) => r.fulfill({ status: 409, json: { code: 'plugin_preview_stale' } }))
    await page.locator(T('ops-add-vault')).click()
    await page.locator(T('toast')).first().waitFor()
    check(same(form, await blocks()), `${tag} 「有变化」的提示出现前后弹框各区块位置或高度变了`)
    await shot('stale')
  })

  // 3) 框打不开：退路替换框所在区域，高度不变；有重试和去新建两个动作
  at(`框打不开 ${size}/${theme}/${lang}`)
  await session(size, theme, lang, '', 'dead', async (page, tag) => {
    await page.locator(T('ops-add-vault')).click()
    await page.locator('.ktf-box').waitFor({ state: 'attached', timeout: 20_000 })
    await page.waitForTimeout(600)
    const before = await heightOf(page, '.ktf')
    await page.locator(T('keytail-frame-fallback')).waitFor({ timeout: 20_000 })
    await page.waitForTimeout(400)
    const after = await heightOf(page, '.ktf')
    check(before === after, `${tag} 退路替换框之后区域高度变了：${before} → ${after}`)
    check((await page.locator(T('keytail-frame-retry')).count()) === 1 && (await page.locator('.ktf-actions a').count()) === 1, `${tag} 退路缺少重试或去新建的动作`)
    const href = await page.locator('.ktf-actions a').getAttribute('href')
    check(!!href && href.startsWith(`${KEYTAIL}/?`) && href.includes('new=api_token') && href.includes('service=cloud_a'), `${tag} 去新建的链接不对：${href}`)
    const vp = SIZES[size]
    const btns = await rects(page, `${T('keytail-frame-fallback')} button, ${T('keytail-frame-fallback')} a`)
    check(btns.length === 2 && btns.every((b) => b[1] + b[3] <= vp.height + 0.5), `${tag} 退路的按钮没有完整可见：${JSON.stringify(btns)}`)
    await page.screenshot({ path: path.join(out, `fallback-${size}-${theme}-${lang}.png`) })
  })

  // 三帧：保管应用取不出凭据、本人确认、指定出站电脑离线。真实弹框只替换同一处的结果。
  const issues = [
    { health: 'needs_you', healthCode: 'credential_unusable', frame: 'credentialUnusable' },
    { health: 'needs_you', healthCode: 'approval', frame: 'needsYou' },
    { health: 'unreachable', healthCode: 'egress_offline', frame: 'egressOffline', egress: { machineId: 'm_lab', machineName: 'Office workstation', online: false } },
  ]
  for (const { frame, ...result } of issues) {
    at(`试连结果 ${size}/${theme}/${lang}/${frame}`)
    await session(size, theme, lang, '', 'ok', async (page, tag) => {
      let releaseResponse
      const responseReady = new Promise((resolve) => { releaseResponse = resolve })
      await page.route('**/ops/connections/svc_gate_pending/test', async (route) => {
        await responseReady
        await route.fulfill({ json: {
          serviceId: 'svc_gate_pending', catalogId: 'cloud_a', name: 'Cloud A', account: '', scope: 'user', writeMode: 'ask', policyEditable: true,
          policy: { read: 'direct', write: 'ask', cost: 'ask', delete: 'ask', unrated: 'ask' }, ...result,
        } })
      })
      await page.locator(T('ops-add-vault')).click()
      await page.frameLocator('iframe:not([data-testid="app-frame"])').locator('#allow').click()
      await page.locator(T('ops-add-connect')).click()
      const dialog = page.locator(T('ops-add-test'))
      await dialog.and(page.locator('[data-state="testing"]')).waitFor({ timeout: 10_000 })
      const blocks = () => rects(page, `${T('ops-add-dialog')} .acd, .acd-h, .acd-body, .acd-test, .acd-f`)
      let before
      try {
        before = await blocks()
      } finally {
        releaseResponse()
      }
      await dialog.and(page.locator(`[data-state="${frame}"]`)).waitFor({ timeout: 10_000 })
      check(same(before, await blocks()), `${tag} ${frame} 提示出现前后弹框区块位置或尺寸变了`)
      await page.screenshot({ path: path.join(out, `test-${frame}-${size}-${theme}-${lang}.png`) })
    })
  }
}

clearTimeout(watchdog)
await browser.close()
await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures }, null, 2))
console.log(`几何门：${checks} 条断言，${failures.length} 条失败`)
failures.slice(0, 60).forEach((f) => console.log(`  ✗ ${f}`))
process.exit(failures.length ? 1 : 0)
