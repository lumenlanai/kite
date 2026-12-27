// 手机链接门：真浏览器里，同意一张要操作密码的卡 → 操作密码弹框出现在最上面且只有一个 → 输对后这张卡完成。
// 桌面控制台、桌面创作台、390 宽（亮 / 暗）各走一遍；390 宽再看关掉弹框后的那一屏，以及调试页、连接服务弹框的主按钮点得到。
// BASE_URL、PLAYWRIGHT_CORE_MODULE、CHROME_BIN、GATE_OUT 同其它几何门；断言失败退出码为 1。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5761'
const out = path.resolve(process.env.GATE_OUT || 'phone-links-gate')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true })
const failures = []
const check = (ok, msg) => { if (!ok) failures.push(msg) }

const PIN = '246810'
const later = (ms) => new Date(Date.now() + ms).toISOString()
const card = (id, name) => ({
  id: `at_${id}`, kind: 'access', status: 'pending', question: '', asker: { kind: 'agent', name: 'Codex' }, createdAt: later(-60_000), expiresAt: later(1_800_000), machineId: 'm1',
  access: { sub: 'attach', sourceId: id, cardStatus: 'pending', scope: 'attach.route', origin: { id: 'm2', name, kind: 'machine' }, target: { id: 'm1', name: '书房电脑', kind: 'machine' }, mode: 'tool', onceSeconds: 900, reason: '要在这台电脑上跑一次构建' },
})
const tunnel = { id: 't1', machineId: 'm1', machineLabel: '书房电脑', port: 5173, title: '预约页', agent: 'Codex', url: 'https://t1.example.test', createdAt: later(-60_000), expiresAt: later(3_600_000) }
const cloudflare = { id: 'cloudflare', name: { zh: 'Cloudflare', en: 'Cloudflare' }, blurb: { zh: '', en: '' }, source: 'official', authKind: 'token', fields: [{ key: 'token', label: { zh: '令牌', en: 'Token' }, secret: true }], provides: ['resources'], tools: [], help: { zh: '', en: '' } }

async function open({ width, theme, focus }) {
  const ctx = await browser.newContext({ viewport: { width, height: width < 700 ? 844 : 900 }, locale: 'zh-CN', colorScheme: theme })
  const page = await ctx.newPage()
  const state = { cards: [card('a', '客厅电脑'), card('b', '工作室电脑')], verified: false, approvals: [] }
  await page.routeWebSocket(/\/ws\//, () => {})
  await page.route((url) => url.origin === origin, async (route) => {
    const req = route.request()
    const { pathname } = new URL(req.url())
    if (req.resourceType() === 'document') return route.fulfill({ response: await route.fetch({ url: `${origin}/e2e/phone-links.html` }) })
    if (!pathname.startsWith('/api/')) return route.continue()
    const json = (body, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) })
    const approve = pathname.match(/^\/api\/attach\/requests\/(\w+)\/approve$/)
    if (approve) {
      state.approvals.push(`${approve[1]}:${state.verified ? 'ok' : 'locked'}`)
      if (!state.verified) return json({ error: 'op_password_required', hasPin: true }, 401)
      state.cards = state.cards.filter((c) => c.id !== `at_${approve[1]}`)
      return json({})
    }
    if (pathname === '/api/auth/op-password/verify') {
      state.verified = req.postDataJSON().pin === PIN
      return state.verified ? json({}) : json({ error: 'op_password_invalid' }, 401)
    }
    if (pathname === '/api/decisions') return json({ decisions: state.cards, kinds: ['ask', 'view'], accessPending: { total: state.cards.length, complete: true } })
    if (pathname === '/api/me/ui-prefs') return json({ uiMode: 'easy', focus, locale: 'zh', revision: 1, setBy: 'user' })
    if (pathname === '/api/debug-tunnels') return json({ tunnels: [tunnel], enabled: true })
    if (pathname === '/api/ops/catalog') return json({ entries: [cloudflare] })
    if (pathname === '/api/ops/overview') return json({ connections: [] })
    return json({ error: 'not_found' }, 404)
  })
  return { ctx, page, state }
}
const top = '[data-testid="waiting-deck-top"]'
// 元素中心点到的就是它自己（没被盖住、也没跑出屏幕）。
const reachable = (locator) => locator.evaluate((el) => {
  const b = el.getBoundingClientRect()
  const hit = document.elementFromPoint(b.left + b.width / 2, b.top + b.height / 2)
  return b.left >= 0 && b.right <= innerWidth && !!hit && (el === hit || el.contains(hit))
})

const SCENES = [
  { name: 'console', width: 1440, theme: 'light', focus: 'developer', shell: '.topbar' },
  { name: 'creator', width: 1440, theme: 'light', focus: 'creator', shell: '[data-testid="creator-shell"]' },
  { name: 'phone-light', width: 390, theme: 'light', focus: 'developer', shell: '[data-testid="waiting-only"]' },
  { name: 'phone-dark', width: 390, theme: 'dark', focus: 'creator', shell: '[data-testid="waiting-only"]' },
]
try {
  for (const scene of SCENES) {
    const { ctx, page, state } = await open(scene)
    const shot = (name) => page.screenshot({ path: path.join(out, `${scene.name}-${name}.png`) })
    try {
      await page.goto(`${origin}/?mock=0&dialog=waiting&dialogFocus=decision:at_b`)
      await page.locator(`${top} [data-decision-id="at_b"]`).waitFor({ timeout: 60000 })
      await page.locator(scene.shell).first().waitFor({ state: 'attached', timeout: 30000 })
      for (const id of ['root-dialogs', 'after-op-password']) check(await page.getByTestId(id).count() === 1, `${scene.name}: ${id} 不是恰好一个`)
      await page.waitForTimeout(1500) // 换牌动效与按钮冷却
      await page.locator(`${top} [data-testid="access-once-btn"]`).click()
      await page.locator('dialog.opw-layer').first().waitFor({ timeout: 10000 })
      check(await page.locator('dialog.opw-layer').count() === 1, `${scene.name}: 操作密码弹框不是恰好一个`)
      check(await reachable(page.locator('.opw-key', { hasText: '5' })), `${scene.name}: 操作密码的按键被盖住或在屏幕外`)
      await shot('op-password')
      for (const n of PIN) await page.locator('.opw-key', { hasText: n }).click()
      await page.locator('dialog.opw-layer').waitFor({ state: 'detached', timeout: 10000 })
      await page.locator(`${top} [data-decision-id="at_a"]`).waitFor({ timeout: 10000 })
      check(state.approvals.join() === 'b:locked,b:ok', `${scene.name}: 同意请求不对 ${state.approvals.join()}`)
      if (scene.width > 700) continue

      await page.getByTestId('waiting-dialog-close').click()
      const rest = page.getByTestId('waiting-rest')
      await rest.waitFor({ timeout: 10000 })
      check(await rest.textContent() === '还有 1 件在等你', `${scene.name}: 还有几件写错 ${await rest.textContent()}`)
      await shot('more')
      await page.getByTestId('waiting-continue').click()
      await page.locator(`${top} [data-decision-id="at_a"]`).waitFor({ timeout: 10000 })
      await page.waitForTimeout(1500)
      await page.locator(`${top} [data-testid="access-once-btn"]`).click()
      await rest.waitFor({ timeout: 15000 })
      check(await rest.textContent() === '没有要处理的了', `${scene.name}: 办完后写错 ${await rest.textContent()}`)
      await shot('none')

      await page.goto(`${origin}/debug?mock=0`)
      await page.getByTestId('dbg-open').waitFor({ timeout: 30000 })
      await page.waitForTimeout(500)
      await shot('debug')
      check(await reachable(page.getByTestId('dbg-open')), `${scene.name}: 调试页的「打开」点不到`)
      await page.goto(`${origin}/ops?mock=0&connect=cloudflare&card=mx_1`)
      await page.getByTestId('ops-add-connect').waitFor({ timeout: 30000 })
      await page.waitForTimeout(500)
      await shot('connect')
      check(await reachable(page.getByTestId('ops-add-connect')), `${scene.name}: 连接服务的主按钮点不到`)
      await page.keyboard.press('Escape')
      await rest.waitFor({ timeout: 10000 })
      check(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `${scene.name}: 页面横向溢出`)
      check(await page.getByTestId('download').count() === 0, `${scene.name}: 换成了下载页`)
    } catch (e) {
      failures.push(`${scene.name}: ${e instanceof Error ? e.message : e}`)
      await shot('failed').catch(() => {})
    } finally {
      await ctx.close()
    }
  }
} finally {
  await writeFile(path.join(out, 'assertions.json'), JSON.stringify({ failures }, null, 2))
  await browser.close()
}
if (failures.length) {
  console.error(failures.join('\n'))
  process.exit(1)
}
console.log(`phone-links-geometry: ${SCENES.length} 组全部通过`)
