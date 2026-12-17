// 名额卡与换档卡几何门：真浏览器里，在「等你决定」里再推进来一张名额卡与一张换档卡，
// ① 其它卡（牌堆顶的卡、后面的卡、整个弹框）的位置与高度前后不变；
// ② 两张新卡本身没有横向溢出、文字行没有末行孤字；
// ③ 换档卡点了模式后卡离开，受理浮层不在文档流里，弹框与牌堆其余盒子不变。
// 1440 / 390 两种宽度 × 浅 / 深 × 中 / 英。在 dev mock 页上运行：BASE_URL、PLAYWRIGHT_CORE_MODULE、CHROME_BIN、GATE_OUT。
// 有断言失败时退出码为 1；测量结果写进 GATE_OUT/assertions.json，截图同目录。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5761'
const out = path.resolve(process.env.GATE_OUT || 'limit-decision-gate')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true })
const failures = []
const results = []
const check = (ok, msg) => { if (!ok) failures.push(msg) }

const VIEWPORTS = [{ width: 1440, height: 900 }, { width: 390, height: 844 }]
const THEMES = ['light', 'dark']
const LANGS = [{ name: 'zh', locale: 'zh-CN' }, { name: 'en', locale: 'en-US' }]

const quotaCard = (now) => ({
  id: 'qf_gate', kind: 'machine_quota', status: 'pending', question: 'A computer couldn\'t connect',
  options: ['machine_quota.manage', 'machine_quota.upgrade', 'machine_quota.dismiss'], asker: { kind: 'product', name: 'Kite' }, createdAt: now,
  machineQuota: { hostname: 'rustdesk-sv', os: 'linux', reason: 'machine_quota_exceeded', maxMachines: 20, currentMachines: 20, upgradable: true, attemptAt: Date.now() },
})
const modeCard = (now) => ({
  id: 'sm_gate', kind: 'secret_mode', status: 'pending', question: 'This conversation can\'t receive the secret',
  options: ['secret_mode.switch:auto', 'secret_mode.switch:acceptEdits', 'secret_mode.dismiss'], asker: { kind: 'session', name: 'Claude Code' }, createdAt: now,
  secretMode: {
    sessionId: 's_gate', sessionTitle: 'Fix deploy', machineId: 'PC-B', machineName: 'PC-B', agent: 'claude-code', name: 'CLOUDFLARE_API_TOKEN', purpose: 'update DNS records',
    reason: 'permission_mode', currentMode: 'bypassPermissions', modes: [{ mode: 'auto', label: 'auto' }, { mode: 'acceptEdits', label: 'acceptEdits' }], recommended: 'auto', resumable: true,
  },
})

// 牌堆里与「其它卡」有关的盒子：弹框、牌堆顶、后面几张。
const measure = (page) => page.evaluate(() => {
  const box = (e) => { if (!e) return null; const b = e.getBoundingClientRect(); return { l: +b.left.toFixed(1), t: +b.top.toFixed(1), w: +b.width.toFixed(1), h: +b.height.toFixed(1) } }
  const backs = [...document.querySelectorAll('[data-testid^="waiting-deck-back-"]')].map(box)
  return { dialog: box(document.querySelector('[data-testid="waiting-dialog"]')), top: box(document.querySelector('[data-testid="waiting-deck-top"]')), backs }
})

// 末行字数：把每个字符放进 Range 量行，取最后一行的非空字符数。
const lastLine = (page, selector) => page.evaluate((sel) => {
  const el = document.querySelector(sel)
  if (!el) return null
  const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT)
  const rows = new Map()
  for (let n = walker.nextNode(); n; n = walker.nextNode()) {
    const text = n.nodeValue || ''
    for (let i = 0; i < text.length; i++) {
      if (/\s/.test(text[i])) continue
      const r = document.createRange()
      r.setStart(n, i)
      r.setEnd(n, i + 1)
      const rect = r.getClientRects()[0]
      if (!rect) continue
      const key = Math.round(rect.top)
      rows.set(key, (rows.get(key) || 0) + 1)
    }
  }
  const tops = [...rows.keys()].sort((a, b) => a - b)
  return tops.length ? { lines: tops.length, last: rows.get(tops[tops.length - 1]) } : null
}, selector)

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

async function showCard(page, kind) {
  for (let i = 0; i < 14; i++) {
    if (await page.locator(`[data-testid="waiting-deck-top"] [data-kind="${kind}"]`).count()) return true
    const next = page.getByTestId('waiting-deck-next')
    if (!(await next.isVisible()) || (await next.isDisabled())) return false
    await next.click()
    await page.waitForTimeout(450)
  }
  return false
}

try {
  for (const viewport of VIEWPORTS) for (const theme of THEMES) for (const lang of LANGS) {
    const label = `${viewport.width}-${theme}-${lang.name}`
    const ctx = await browser.newContext({ viewport, locale: lang.locale, colorScheme: theme })
    const page = await ctx.newPage()
    try {
      await ctx.addInitScript(([t, l]) => { try { localStorage.setItem('kite.theme', t); localStorage.setItem('kite.lang', l) } catch { /* 无存储时按浏览器设置 */ } }, [theme, lang.name])
      await openDeck(page)
      await page.waitForTimeout(1800) // 弹框与牌堆入场动画播完再量，否则「前」量在动画中途
      const before = await measure(page)
      const now = new Date().toISOString()
      await page.evaluate(([q, m]) => { window.__KITE_MOCK_PUSH_DECISION__(q); window.__KITE_MOCK_PUSH_DECISION__(m) }, [quotaCard(now), modeCard(now)])
      await page.waitForTimeout(1500)
      const after = await measure(page)
      // 新卡最新，排在牌堆最后：其它卡与弹框的盒子前后一致（后面的卡可以多出几张，只比较原有的几张）。
      const same = (a, b) => JSON.stringify(a) === JSON.stringify(b)
      check(same(before.dialog, after.dialog), `${label}: 弹框位置或大小变了 ${JSON.stringify([before.dialog, after.dialog])}`)
      check(same(before.top, after.top), `${label}: 牌堆顶的卡位置或大小变了 ${JSON.stringify([before.top, after.top])}`)
      check(same(before.backs, after.backs.slice(0, before.backs.length)), `${label}: 后面的卡位置或大小变了 ${JSON.stringify([before.backs, after.backs])}`)

      const cards = {}
      for (const [kind, sels] of [['machine_quota', ['mqc-title', 'mqc-sub', 'mqc-count']], ['secret_mode', ['smc-title', 'smc-wants', 'smc-reason']]]) {
        const shown = await showCard(page, kind)
        check(shown, `${label}: 没找到 ${kind} 卡`)
        if (!shown) continue
        await page.waitForTimeout(500)
        const overflow = await page.evaluate((k) => {
          const card = document.querySelector(`[data-testid="waiting-deck-top"] [data-kind="${k}"]`)
          return { card: card.scrollWidth - card.clientWidth, doc: document.documentElement.scrollWidth - window.innerWidth }
        }, kind)
        check(overflow.card <= 1 && overflow.doc <= 1, `${label} ${kind}: 横向溢出 ${JSON.stringify(overflow)}`)
        const lines = {}
        for (const id of sels) {
          const m = await lastLine(page, `[data-testid="waiting-deck-top"] [data-testid="${id}"]`)
          lines[id] = m
          check(!m || m.lines < 2 || m.last >= 2, `${label} ${kind} ${id}: 末行孤字 ${JSON.stringify(m)}`)
        }
        cards[kind] = { overflow, lines }
        await page.screenshot({ path: path.join(out, `${label}-${kind}.png`) })
      }
      // 换档卡点了模式：卡离开、浮层说「正在换」；弹框与牌堆的盒子不变，浮层不在文档流里。
      const picked = { before: await measure(page) }
      await page.locator('[data-testid="waiting-deck-top"] [data-testid="smc-switch"]').first().click()
      await page.getByTestId('toast').first().waitFor({ timeout: 5000 }).catch(() => {})
      await page.waitForTimeout(1200)
      picked.after = await measure(page)
      picked.toast = await page.evaluate(() => {
        const host = document.querySelector('[data-testid="toast"]')?.closest('.toast-host')
        return { text: document.querySelector('[data-testid="toast"]')?.textContent?.trim() ?? '', position: host ? getComputedStyle(host).position : '' }
      })
      check(same(picked.before.dialog, picked.after.dialog), `${label}: 答换档卡后弹框位置或大小变了 ${JSON.stringify([picked.before.dialog, picked.after.dialog])}`)
      check(same(picked.before.top, picked.after.top), `${label}: 答换档卡后牌堆顶位置或大小变了 ${JSON.stringify([picked.before.top, picked.after.top])}`)
      check(same(picked.after.backs, picked.before.backs.slice(0, picked.after.backs.length)), `${label}: 答换档卡后后面的卡位置或大小变了 ${JSON.stringify([picked.before.backs, picked.after.backs])}`)
      check(/Fix deploy/.test(picked.toast.text) && ['fixed', 'absolute'].includes(picked.toast.position), `${label}: 受理浮层不对 ${JSON.stringify(picked.toast)}`)
      check(!(await page.locator('[data-kind="secret_mode"][data-testid="decision-card"]').count()), `${label}: 换档卡点了模式后还在牌堆里`)
      results.push({ label, before, after, cards, picked })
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
console.log(`limit-decision-geometry: ${results.length} 组全部通过`)
