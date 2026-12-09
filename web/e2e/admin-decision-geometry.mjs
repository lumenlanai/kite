// 管理员操作卡与授权终端弹框几何门：真浏览器里，
// ① 同一张卡在 9 种状态之间切换，卡内每个节点（提问、状态胶囊、正文、按钮位）的位置与大小前后不变，卡本身没有横向溢出；
// ② 授权终端弹框在 4 种状态之间切换，弹框、终端、状态行、按钮的位置与大小前后不变，状态行始终一行。
// 1440 / 390 两种宽度 × 浅 / 深 × 中 / 英。在 dev mock 页上运行：BASE_URL、PLAYWRIGHT_CORE_MODULE、CHROME_BIN、GATE_OUT。
// 有断言失败时退出码为 1；测量结果写进 GATE_OUT/assertions.json，截图同目录。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5761'
const out = path.resolve(process.env.GATE_OUT || 'admin-decision-gate')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true })
const failures = []
const results = []
const check = (ok, msg) => { if (!ok) failures.push(msg) }

const VIEWPORTS = [{ width: 1440, height: 900 }, { width: 390, height: 844 }]
const THEMES = ['light', 'dark']
const LANGS = [{ name: 'zh', locale: 'zh-CN' }, { name: 'en', locale: 'en-US' }]

const CARD_STATES = [
  { name: 'requested', over: {} },
  { name: 'awaiting_password', over: { state: 'awaiting_password' } },
  { name: 'running', over: { state: 'running', unreachable: true } },
  { name: 'succeeded', over: { state: 'succeeded', exitCode: 0 } },
  { name: 'failed', over: { state: 'failed', exitCode: 2 } },
  { name: 'auth_failed', over: { state: 'auth_failed' } },
  { name: 'timeout', over: { state: 'timeout', phase: 'run', exitConfirmed: false } },
  { name: 'cancelled', over: { state: 'cancelled', cancelledBy: 'initiator' } },
  { name: 'machine_offline', over: { state: 'machine_offline', outcomeKnown: false } },
]
const DIALOG_STATES = ['requested', 'awaiting_password', 'running', 'succeeded']
const ENDED = new Set(['succeeded', 'failed', 'auth_failed', 'timeout', 'cancelled', 'machine_offline'])

const adminCard = (over, pending = false) => ({
  id: 'am_adm_gate', kind: 'access', status: !pending && ENDED.has(over.state) ? 'answered' : 'pending', question: '', asker: { kind: 'agent', name: '' },
  createdAt: new Date().toISOString(), expiresAt: new Date(Date.now() + 1_800_000).toISOString(), machineId: 'm1',
  access: {
    sub: 'admin', sourceId: 'adm_gate', cardStatus: 'pending', origin: { id: 's1', name: 'Fix sandbox', kind: 'session' }, target: { id: 'm1', name: 'lgt-pc', kind: 'machine' },
    admin: {
      runId: 'adm_gate', state: 'requested', kind: 'template', template: 'sandbox_enable', summary: { zh: '为 Antigravity 开启沙箱支持', en: 'Turn on sandbox support for Antigravity' },
      command: 'sandbox_enable --agent antigravity', full: "/usr/bin/sudo -k -- /bin/sh -euc 'sysctl -w kernel.apparmor_restrict_unprivileged_userns=0' kite-admin",
      initiator: { name: 'Fix sandbox' }, initiatorKind: 'agent', timeoutSeconds: 120, opens: 0, ...over,
    },
  },
})

const NODES = {
  by: '[data-testid="admin-by"]', question: '[data-testid="access-question"]', pill: '[data-testid="admin-pill"]', body: '[data-testid="access-body"]',
  foot: '.ac-foot', reject: '[data-testid="access-reject"]',
}
const measureCard = (page) => page.evaluate((nodes) => {
  const top = document.querySelector('[data-testid="waiting-deck-top"] [data-admin-state]')
  if (!top) return null
  const box = (e) => { if (!e) return null; const b = e.getBoundingClientRect(); return { l: +b.left.toFixed(1), t: +b.top.toFixed(1), w: +b.width.toFixed(1), h: +b.height.toFixed(1) } }
  const res = { card: box(top), overflow: top.scrollWidth - top.clientWidth }
  for (const [k, sel] of Object.entries(nodes)) res[k] = box(top.querySelector(sel))
  const pill = top.querySelector(nodes.pill)
  res.pillClipped = pill ? pill.scrollWidth - pill.clientWidth : 0
  // 右边的按钮位：「确认并执行」或「知道了」，两者占同一个位置。
  const btns = [...top.querySelectorAll('.ac-foot button')]
  res.slot = box(btns[btns.length - 1])
  return res
}, NODES)

const DIALOG = {
  dialog: '[data-testid="admin-terminal-dialog"] [role="dialog"]', term: '[data-testid="admin-terminal"]', line: '[data-testid="admin-line"]', transit: '[data-testid="admin-transit"]',
  cancel: '[data-testid="admin-cancel"]', close: '[data-testid="admin-close"]',
}
const measureDialog = (page) => page.evaluate((nodes) => {
  const box = (e) => { if (!e) return null; const b = e.getBoundingClientRect(); return { l: +b.left.toFixed(1), t: +b.top.toFixed(1), w: +b.width.toFixed(1), h: +b.height.toFixed(1) } }
  const res = {}
  for (const [k, sel] of Object.entries(nodes)) res[k] = box(document.querySelector(sel))
  res.docOverflow = document.documentElement.scrollWidth - window.innerWidth
  return res
}, DIALOG)

async function openDeck(page) {
  const url = new URL('/devices', origin)
  url.search = new URLSearchParams({ mock: '1', mockChoices: '1', dialog: 'waiting' })
  await page.goto(url.href)
  const easy = page.getByTestId('uimode-pick-easy')
  const top = page.getByTestId('waiting-deck-top').last()
  await top.or(easy).first().waitFor({ timeout: 30000 })
  if (await easy.isVisible()) {
    await easy.click()
    await page.goto(url.href)
  }
  await top.waitFor({ timeout: 30000 })
  await page.evaluate(() => document.fonts.ready)
  await page.waitForFunction(() => typeof window.__KITE_MOCK_PUSH_DECISION__ === 'function', null, { timeout: 30000 })
}

async function showAdminCard(page) {
  for (let i = 0; i < 14; i++) {
    if (await page.locator('[data-testid="waiting-deck-top"] [data-admin-state]').count()) return true
    const next = page.getByTestId('waiting-deck-next')
    if (!(await next.isVisible()) || (await next.isDisabled())) return false
    await next.click()
    await page.waitForTimeout(450)
  }
  return false
}

const push = (page, over, pending = false) => page.evaluate((d) => window.__KITE_MOCK_PUSH_DECISION__(d), adminCard(over, pending))
const same = (a, b) => JSON.stringify(a) === JSON.stringify(b)

try {
  for (const viewport of VIEWPORTS) for (const theme of THEMES) for (const lang of LANGS) {
    const label = `${viewport.width}-${theme}-${lang.name}`
    const ctx = await browser.newContext({ viewport, locale: lang.locale, colorScheme: theme })
    const page = await ctx.newPage()
    try {
      await ctx.addInitScript(([t, l]) => { try { localStorage.setItem('kite.theme', t); localStorage.setItem('kite.lang', l) } catch { /* 无存储时按浏览器设置 */ } }, [theme, lang.name])
      await openDeck(page)
      await page.waitForTimeout(1800)
      await push(page, {})
      await page.waitForTimeout(800)
      const shown = await showAdminCard(page)
      check(shown, `${label}: 没找到管理员操作卡`)
      if (!shown) continue
      await page.waitForTimeout(600)

      const cards = {}
      let base = null
      for (const { name, over } of CARD_STATES) {
        await push(page, over)
        await page.waitForTimeout(500)
        const m = await measureCard(page)
        check(!!m, `${label} ${name}: 卡不见了`)
        if (!m) continue
        cards[name] = m
        check(m.overflow <= 1, `${label} ${name}: 卡横向溢出 ${m.overflow}`)
        check(m.pillClipped <= 1, `${label} ${name}: 状态胶囊横向被裁 ${m.pillClipped}`)
        if (!base) base = m
        else for (const k of Object.keys(NODES).concat(['card', 'slot'])) check(same(base[k], m[k]), `${label} ${name}: ${k} 位置或大小变了 ${JSON.stringify([base[k], m[k]])}`)
        await page.screenshot({ path: path.join(out, `${label}-card-${name}.png`) })
      }

      // 授权终端弹框：重新进入页面，卡在「等你处理」时点「确认并执行」打开，再逐个状态切换（弹框只看 admin 状态，卡始终留在牌堆里）。
      await openDeck(page)
      await page.waitForTimeout(1800)
      await push(page, {}, true)
      await page.waitForTimeout(800)
      check(await showAdminCard(page), `${label}: 弹框阶段没找到管理员操作卡`)
      await page.waitForTimeout(900)
      await page.locator('[data-testid="waiting-deck-top"] [data-testid="admin-run"]').click()
      await page.locator(DIALOG.dialog).first().waitFor({ timeout: 10000 })
      await page.waitForTimeout(700)
      const dialogs = {}
      let dbase = null
      for (const name of DIALOG_STATES) {
        await push(page, { ...CARD_STATES.find((s) => s.name === name).over, state: name }, true)
        await page.waitForTimeout(500)
        const m = await measureDialog(page)
        dialogs[name] = m
        check(m.docOverflow <= 1, `${label} 弹框 ${name}: 页面横向溢出 ${m.docOverflow}`)
        check(m.line && m.line.h <= 24, `${label} 弹框 ${name}: 状态行不是一行 ${JSON.stringify(m.line)}`)
        if (!dbase) dbase = m
        else for (const k of Object.keys(DIALOG)) check(same(dbase[k], m[k]), `${label} 弹框 ${name}: ${k} 位置或大小变了 ${JSON.stringify([dbase[k], m[k]])}`)
        await page.screenshot({ path: path.join(out, `${label}-dialog-${name}.png`) })
      }
      results.push({ label, cards, dialogs })
    } finally {
      await ctx.close()
    }
  }
} finally {
  await writeFile(path.join(out, 'assertions.json'), JSON.stringify({ failures, results }, null, 2))
  await browser.close()
}
if (failures.length) {
  console.error(failures.join('\n'))
  process.exit(1)
}
console.log(`admin-decision-geometry: ${results.length} 组全部通过`)
