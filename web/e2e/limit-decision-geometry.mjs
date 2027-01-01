// 名额卡与换档卡几何门：真浏览器里，在「等你决定」里再推进来一张名额卡与一张换档卡，
// ① 其它卡（牌堆顶的卡、后面的卡、整个弹框）的位置与高度前后不变；
// ② 两张新卡本身没有横向溢出、文字行没有末行孤字；
// ③ 换档卡点了模式后卡离开，受理浮层不在文档流里，弹框与牌堆其余盒子不变。
// ④ 清除卡（删电脑时勾选清除出的卡）在待决、正在清除、终态三种样子之间切换：卡的外框与弹框、牌堆其余盒子前后不变，只换状态行与按钮行；
//    删机完成弹框带「还差一步」一行与「去确认」，弹框是模态的，页面上的电脑卡片位置不变。
// ⑤ 受限登录：新电脑接入卡、去连接卡、忘记操作密码、添加电脑里换成「重新登录后办理」，点了没跳成时浮层出现，
//    卡与弹框的位置和大小前后不变，按钮不溢出。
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

const storageCard = (now) => ({
  id: 'sc_gate', kind: 'storage_cleanup', status: 'pending', question: 'Permanently delete 101 archives',
  asker: { kind: 'product', name: 'Kite' }, createdAt: now,
  storageCleanup: {
    id: 'sc_gate', decisionId: 'sc_gate', mode: 'purge', state: 'previewed', items: [], bytes: 413696, externalRefsUnknown: false,
    expiresAt: now, createdAt: now, selections: [], results: [], group: { id: 'sc_gate', tickets: 1, items: 101, bytes: 413696 },
  },
})

const connectCard = (now) => ({
  id: 'mx_gate', kind: 'ops_call', status: 'pending', question: '', webEntry: false, asker: { kind: 'agent', name: 'Codex' }, createdAt: now, expiresAt: new Date(Date.now() + 3_600_000).toISOString(),
  opsCall: { callId: 'mx_gate', serviceId: '', serviceName: 'Cloud A', tool: 'connect', toolLabel: '', risk: 'write', status: 'awaiting_confirmation', kind: 'connect', catalogId: 'cloud_a', who: { kind: 'agent', name: 'Codex' }, createdAt: now, expiresAt: new Date(Date.now() + 3_600_000).toISOString() },
})

// 受限登录：开发页的示例登录没有这种票，直接把登录状态置成受限，并让退出失败（停在原页，看浮层）。
const restrict = (page) => page.evaluate(() => {
  const pinia = [...document.querySelectorAll('*')].map((e) => e.__vue_app__).find(Boolean).config.globalProperties.$pinia
  window.__gatePinia = pinia
  pinia._s.get('auth').webEntry = true
  // 示例接入卡不带服务端的标注，这里补上。
  const enroll = pinia._s.get('decisions').items.find((d) => d.id === 'en_enroll')
  if (enroll) enroll.webEntry = false
  pinia._s.get('auth').relogin = async () => { throw new Error('offline') }
})
const RELOGIN = { zh: '重新登录后办理', en: 'Sign in again to continue' }
const FORGOT = { zh: '忘记密码？重新登录后重设', en: 'Forgot it? Sign in again to reset' }
const FAILED = { zh: '没能重新登录', en: 'start sign-in' }

/** 在 root 里点「重新登录后办理」：浮层出现前后 root 与按钮的盒子不变，按钮不溢出，之后仍可点。 */
async function checkRelogin(page, root, lang, label, name, words = RELOGIN) {
  const button = page.locator(`${root} [data-testid="relogin"]`)
  await button.waitFor({ timeout: 10000 })
  await page.waitForTimeout(700)
  // 上一处留下的浮层要先收起，否则「前」里已经有浮层，前后比较就没有意义。
  await page.waitForFunction(() => !document.querySelector('[data-testid="toast"]'), null, { timeout: 15000 }).catch(() => check(false, `${label} ${name}: 点之前上一条浮层还没收起`))
  const boxes = () => page.evaluate((sel) => [sel, `${sel} [data-testid="relogin"]`].map((s) => {
    const e = document.querySelector(s)
    const b = e.getBoundingClientRect()
    return { l: +b.left.toFixed(1), t: +b.top.toFixed(1), w: +b.width.toFixed(1), h: +b.height.toFixed(1), over: e.scrollWidth - e.clientWidth }
  }), root)
  const before = await boxes()
  check((await button.count()) === 1 && (await button.innerText()).trim() === words[lang], `${label} ${name}: 按钮文字或个数不对`)
  const rows = await button.evaluate((e) => { const r = document.createRange(); r.selectNodeContents(e); return new Set([...r.getClientRects()].map((b) => Math.round(b.top))).size })
  check(rows === 1, `${label} ${name}: 按钮文字折成 ${rows} 行`)
  await page.screenshot({ path: path.join(out, `${label}-relogin-${name}.png`) })
  await button.click()
  const toast = page.getByTestId('toast').filter({ hasText: FAILED[lang] }).first()
  await toast.waitFor({ timeout: 5000 }).catch(() => check(false, `${label} ${name}: 没跳成时没有浮层`))
  await page.waitForTimeout(400)
  const after = await boxes()
  check(JSON.stringify(before) === JSON.stringify(after), `${label} ${name}: 浮层出现前后位置或大小变了 ${JSON.stringify([before, after])}`)
  check(after.every((b) => b.over <= 1), `${label} ${name}: 横向溢出 ${JSON.stringify(after)}`)
  check(await button.isEnabled(), `${label} ${name}: 没跳成后按钮不能再点`)
  await page.screenshot({ path: path.join(out, `${label}-relogin-${name}-toast.png`) })
  return { before, after }
}

async function checkRestricted(page, lang, label) {
  await openDeck(page, { access: 'enroll' }) // 示例数据里自带的新电脑接入卡
  await page.waitForTimeout(1800)
  await page.evaluate((cards) => cards.forEach((c) => window.__KITE_MOCK_PUSH_DECISION__(c)), [connectCard(new Date().toISOString())])
  await restrict(page)
  await page.waitForTimeout(800)
  check(!(await page.getByTestId('notify-bell').count()), `${label}: 受限登录里还有通知铃铛`)
  const boxes = {}
  const TOP = '[data-testid="waiting-deck-top"]'
  for (const [name, sel] of [['enroll', '[data-testid="enroll-host"]'], ['connect', '[data-variant="connect"]']]) {
    let shown = false
    for (let i = 0; i < 20 && !(shown = (await page.locator(`${TOP} ${sel}`).count()) > 0); i++) {
      const next = page.getByTestId('waiting-deck-next')
      if (!(await next.isVisible()) || (await next.isDisabled())) break
      await next.click()
      await page.waitForTimeout(450)
    }
    check(shown, `${label}: 受限登录里没找到 ${name} 卡`)
    // 翻页时上一张卡离场完成前还在牌堆顶，等它走了再按「顶上这一张」断言。
    if (shown) await page.waitForFunction((s) => document.querySelectorAll(s).length === 1, `${TOP} [data-testid="relogin"]`, { timeout: 10000 }).catch(() => check(false, `${label} ${name}: 牌堆顶一直不是恰好一个按钮`))
    if (shown) boxes[name] = await checkRelogin(page, TOP, lang, label, name)
  }
  check((await page.locator(`${TOP} [data-testid="ops-call-reject"]`).count()) === 1, `${label}: 去连接卡上「不用了」不见了`)
  await page.goto(new URL('/devices?mock=1', origin).href)
  await page.getByTestId('dev-add').waitFor({ timeout: 30000 })
  await restrict(page)
  await page.getByTestId('dev-add').click()
  boxes.add = await checkRelogin(page, '[data-testid="install-dialog"]', lang, label, 'add-computer')
  await page.keyboard.press('Escape')
  await page.evaluate(() => { void window.__gatePinia._s.get('opPassword').runChallenge(true) })
  boxes.forgot = await checkRelogin(page, '.opw-forgot', lang, label, 'forgot-password', FORGOT)
  return boxes
}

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

async function openDeck(page, extra = {}) {
  const url = new URL('/devices', origin)
  url.search = new URLSearchParams({ mock: '1', mockChoices: '1', dialog: 'waiting', ...extra })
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

async function showCard(page, kind, max = 14) {
  for (let i = 0; i < max; i++) {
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
      // 清除卡：待决 → 确认后「正在清除」→ 再看一次结果「已清除」→ 知道了。三种样子里卡的外框与弹框、牌堆其余盒子不变。
      const scSel = '[data-testid="waiting-deck-top"] [data-kind="storage_cleanup"]'
      const scBox = () => page.evaluate((sel) => {
        const e = document.querySelector(sel)
        if (!e) return null
        const b = e.getBoundingClientRect()
        return { l: +b.left.toFixed(1), t: +b.top.toFixed(1), w: +b.width.toFixed(1), h: +b.height.toFixed(1), overflow: e.scrollWidth - e.clientWidth }
      }, scSel)
      // 前面换档卡走完之后牌堆是空的：重新打开一次，在干净的牌堆里量清除卡。
      await openDeck(page)
      await page.waitForTimeout(1800)
      await page.evaluate((c) => window.__KITE_MOCK_PUSH_DECISION__(c), storageCard(new Date().toISOString()))
      await page.waitForTimeout(1500)
      const scShown = await showCard(page, 'storage_cleanup', 60)
      const scDebug = scShown ? null : await page.evaluate(() => ({
        topKinds: [...document.querySelectorAll('[data-testid="waiting-deck-top"] [data-kind]')].map((e) => e.getAttribute('data-kind')),
        anyKinds: [...new Set([...document.querySelectorAll('[data-kind]')].map((e) => e.getAttribute('data-kind')))],
        backs: document.querySelectorAll('[data-testid^="waiting-deck-back-"]').length,
        next: (() => { const n = document.querySelector('[data-testid="waiting-deck-next"]'); return n ? { disabled: n.disabled, text: n.textContent?.trim() } : null })(),
        dialog: !!document.querySelector('[data-testid="waiting-dialog"]'),
        url: location.href,
      }))
      check(scShown, `${label}: 没找到 storage_cleanup 卡 ${JSON.stringify(scDebug)}`)
      const storage = {}
      if (scShown) {
        const stage = async (name, stageName) => {
          await page.locator(`${scSel}[data-stage="${stageName}"]`).waitFor({ timeout: 5000 })
          await page.waitForTimeout(400)
          storage[name] = { card: await scBox(), deck: await measure(page), text: (await page.locator(`${scSel} [data-testid="csc-status"], ${scSel} [data-testid="csc-hint"]`).first().textContent())?.trim() }
          await page.screenshot({ path: path.join(out, `${label}-storage-${name}.png`) })
        }
        await stage('pending', 'pending')
        await page.locator(`${scSel} [data-testid="csc-confirm"]`).click()
        await stage('deleting', 'deleting')
        await page.locator(`${scSel} [data-testid="csc-recheck"]`).click()
        await stage('final', 'final')
        for (const name of ['deleting', 'final']) {
          check(same(storage.pending.card && { ...storage.pending.card, overflow: 0 }, storage[name].card && { ...storage[name].card, overflow: 0 }), `${label}: 清除卡 待决→${name} 外框位置或大小变了 ${JSON.stringify([storage.pending.card, storage[name].card])}`)
          check(same(storage.pending.deck, storage[name].deck), `${label}: 清除卡 待决→${name} 弹框或牌堆的盒子变了 ${JSON.stringify([storage.pending.deck, storage[name].deck])}`)
        }
        check(storage.pending.card.overflow <= 1 && storage.final.card.overflow <= 1 && !!storage.final.text && storage.final.text !== storage.pending.text, `${label}: 清除卡横向溢出或终态没有状态行 ${JSON.stringify(storage)}`)
        await page.locator(`${scSel} [data-testid="csc-ack"]`).click()
        await page.waitForTimeout(600)
        check(!(await page.locator('[data-kind="storage_cleanup"][data-testid="decision-card"]').count()), `${label}: 清除卡点「知道了」后还在牌堆里`)
      }
      // 删机完成弹框（1440 浅色各语言各一次）：勾选清除并移除后弹出「还差一步」一行与「去确认」；弹框是模态的，背后的电脑卡片位置不变。
      const removed = {}
      if (viewport.width === 1440 && theme === 'light') {
        await page.keyboard.press('Escape')
        await page.getByTestId('waiting-dialog').waitFor({ state: 'detached', timeout: 5000 }).catch(() => {})
        const pcBoxes = () => page.evaluate(() => [...document.querySelectorAll('[data-testid="dev-pc"]')].map((e) => { const b = e.getBoundingClientRect(); return [Math.round(b.left), Math.round(b.top), Math.round(b.width), Math.round(b.height)] }))
        const online = page.locator('[data-testid="dev-pc"]:not(.off)').first()
        await online.waitFor({ timeout: 15000 })
        removed.before = await pcBoxes()
        await online.click({ button: 'right' })
        await page.locator('.ctx-item.danger').click()
        await page.locator('.apt-box').check()
        await page.locator('.cd-confirm').click()
        await page.locator('.cd-box .cd-lines li').nth(2).waitFor({ timeout: 5000 })
        await page.waitForTimeout(400)
        removed.after = await pcBoxes()
        removed.lines = await page.locator('.cd-box .cd-lines li').allTextContents()
        removed.buttons = await page.locator('.cd-box .cd-btn').allTextContents()
        await page.screenshot({ path: path.join(out, `${label}-removed-dialog.png`) })
        check(same(removed.before, removed.after), `${label}: 删机完成弹框出现后电脑卡片位置变了 ${JSON.stringify([removed.before, removed.after])}`)
        check(removed.lines.length >= 4 && /101/.test(removed.lines[0]) && /2/.test(removed.lines[1]), `${label}: 删机完成弹框缺「还差一步」或「其他账号」一行 ${JSON.stringify(removed.lines)}`)
        check(removed.buttons.map((x) => x.trim()).join('|') === (lang.name === 'zh' ? '关闭|去确认' : 'Close|Review'), `${label}: 删机完成弹框的按钮不对 ${JSON.stringify(removed.buttons)}`)
      }
      const restricted = await checkRestricted(page, lang.name, label)
      results.push({ label, before, after, cards, picked, storage, removed, restricted })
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
