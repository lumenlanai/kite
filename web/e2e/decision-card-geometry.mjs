// 决策卡几何门（统一发卡 · 提问卡要定的点）：真浏览器里打开调试页的三个场景（approval-card、approval-flow、decision-brief），
// ① 正文和按钮都可见、不越出卡片，卡片自己不横向溢出、不纵向滚动，卡内至多一个滚动区；
// ② 同一场景里所有卡片大小一致（卡片放在与「等你决定」弹框同尺寸的框里）；
// ③ 答复前后卡片外框不变：点同意 / 不同意 / 不需要了 / 重试，卡在原位翻成结局，点「知道了」才收起，期间位置与大小前后不变；
// ④ 点开依据、补充说明前后卡片外框不变（展开的内容在卡内滚动）。
// ⑤ 发布与验收环境的卡和授权弹框：提示出现前、中、后每一行、每个按钮的位置与大小不变；390 与 360 宽时两个按钮都完整可见、高度不小于 44、不与到期时间重叠；桌面与 390 宽，点开明细或改动前后每一行、按钮都完整可见。
// 中 / 英 × 浅 / 深。在 dev 服务器上运行：BASE_URL、PLAYWRIGHT_CORE_MODULE、CHROME_BIN、GATE_OUT。
// 有断言失败时退出码为 1；测量结果写进 GATE_OUT/assertions.json，截图同目录。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5761'
const out = path.resolve(process.env.GATE_OUT || 'decision-card-gate')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true })
const failures = []
const results = []
const check = (ok, msg) => { if (!ok) failures.push(msg) }

const THEMES = ['light', 'dark']
const LANGS = [{ name: 'zh', locale: 'zh-CN' }, { name: 'en', locale: 'en-US' }]
const TOLERANCE = 1

function sceneUrl(scene, lang, theme, extra = {}) {
  const url = new URL('/preview.html', origin)
  url.search = new URLSearchParams({ scene, lang, theme, ...extra })
  return url.href
}

async function openScene(page, url) {
  await page.goto(url)
  await page.locator('[data-testid="decision-card"]').first().waitFor({ timeout: 30000 })
  await page.evaluate(() => document.fonts.ready)
  await page.waitForTimeout(300)
}

// 量每张卡：外框、所在框、溢出、卡内滚动区个数、问题与按钮是否都在卡内。caseName 为空量整页。
const measure = (page, caseName) => page.evaluate((only) => {
  const box = (e) => { const b = e.getBoundingClientRect(); return { l: +b.left.toFixed(1), t: +b.top.toFixed(1), w: +b.width.toFixed(1), h: +b.height.toFixed(1) } }
  const figures = [...document.querySelectorAll('figure[data-case]')].filter((f) => !only || f.dataset.case === only)
  return figures.flatMap((fig) => [...fig.querySelectorAll('[data-testid="decision-card"]')].map((card, index) => {
    const frame = card.parentElement
    const cardBox = box(card)
    const inside = (el) => {
      const b = el.getBoundingClientRect()
      return b.width > 0 && b.height > 0 && b.left >= cardBox.l - 1 && b.right <= cardBox.l + cardBox.w + 1 && b.top >= cardBox.t - 1 && b.bottom <= cardBox.t + cardBox.h + 1
    }
    // 在可滚动内容区里的按钮（如展开依据）可以被滚出视野，只查直接摆在卡上的按钮。
    const buttons = [...card.querySelectorAll('button')].filter((b) => !b.closest('.dc-brief, .dc-facts'))
    const question = card.querySelector('.dc-question')
    const scrolling = [...card.querySelectorAll('*')].filter((el) => {
      const overflow = getComputedStyle(el).overflowY
      return (overflow === 'auto' || overflow === 'scroll') && el.scrollHeight > el.clientHeight + 1
    })
    return {
      case: fig.dataset.case,
      index,
      card: cardBox,
      frame: box(frame),
      overflowX: card.scrollWidth - card.clientWidth,
      overflowY: card.scrollHeight - card.clientHeight,
      scrollRegions: scrolling.length,
      questionInside: question ? inside(question) : true,
      buttonsOutside: buttons.filter((b) => !inside(b)).map((b) => b.dataset.testid || b.textContent.trim().slice(0, 12)),
      buttons: buttons.length,
    }
  }))
}, caseName ?? null)

const sameBox = (a, b) => ['l', 't', 'w', 'h'].every((k) => Math.abs(a[k] - b[k]) <= TOLERANCE)

// 一张静态卡自己的断言。
function checkCard(label, m) {
  check(m.card.w <= m.frame.w + TOLERANCE && m.card.h <= m.frame.h + TOLERANCE, `${label}: 卡片比所在的框还大 ${JSON.stringify([m.card, m.frame])}`)
  check(m.overflowX <= TOLERANCE, `${label}: 卡片横向溢出 ${m.overflowX}`)
  check(m.overflowY <= TOLERANCE, `${label}: 卡片自己在纵向滚动（内容撑出 ${m.overflowY}px）`)
  // 改前的老样子（一大段背景已点开，问题与背景各一个滚动区）只作对照，不是新设计，不查滚动区个数。
  const before = m.case === '8-before-open' || (m.case === '0-compare' && m.index === 0)
  check(before || m.scrollRegions <= 1, `${label}: 卡内有 ${m.scrollRegions} 个滚动区，只允许一个`)
  check(m.questionInside, `${label}: 问题没有完整落在卡内`)
  check(m.buttonsOutside.length === 0, `${label}: 按钮越出卡片 ${JSON.stringify(m.buttonsOutside)}`)
}

// 同一场景里所有卡一样大。
function checkSameSize(label, cards) {
  const first = cards[0]
  for (const m of cards) check(Math.abs(m.card.w - first.card.w) <= TOLERANCE && Math.abs(m.card.h - first.card.h) <= TOLERANCE, `${label}: ${m.case}#${m.index} 与 ${first.case}#${first.index} 大小不同 ${JSON.stringify([m.card, first.card])}`)
}

const ackEnabled = () => {
  const b = document.querySelector('[data-testid="decision-approval-ack"]')
  return !!b && !b.disabled
}
const retryShown = () => !!document.querySelector('[data-testid="decision-approval-retry"]')
const settledAfterRetry = () => {
  const b = document.querySelector('[data-testid="decision-approval-ack"]')
  return !!b && !b.disabled && !document.querySelector('[data-testid="decision-approval-retry"]')
}

// 答复流程：每一步都是「点一个按钮 → 等到结局出现」，前后卡片外框不变；最后点「知道了」，卡片收起，所在的框不变。
const FLOWS = {
  '1-approve-success': [
    { click: 'decision-approve', until: ackEnabled },
    { click: 'decision-approval-ack', gone: true },
  ],
  '2-approve-fail-retry': [
    { click: 'decision-approve', until: retryShown },
    { click: 'decision-approval-retry', until: settledAfterRetry },
    { click: 'decision-approval-ack', gone: true },
  ],
  '3-approve-unknown': [
    { click: 'decision-approve', until: retryShown },
    { click: 'decision-approval-retry', until: settledAfterRetry },
    { click: 'decision-approval-ack', gone: true },
  ],
  '4-dismiss': [
    { click: 'decision-dismiss', until: ackEnabled },
    { click: 'decision-approval-ack', gone: true },
  ],
  '5-decline': [
    { click: 'decision-decline', until: ackEnabled },
    { click: 'decision-approval-ack', gone: true },
  ],
}

async function runFlow(page, label, name) {
  const [first] = await measure(page, name)
  check(!!first, `${label}: 没找到卡片`)
  if (!first) return null
  checkCard(`${label} 答复前`, first)
  const steps = []
  let n = 0
  for (const step of FLOWS[name]) {
    n++
    const button = page.locator(`[data-testid="${step.click}"]`).first()
    await button.waitFor({ state: 'visible', timeout: 10000 })
    await button.click()
    if (step.gone) {
      await page.locator('[data-testid="flow-gone"]').waitFor({ timeout: 5000 }).catch(() => {})
      const gone = await page.locator('[data-testid="flow-gone"]').count()
      check(gone === 1, `${label} 第 ${n} 步（${step.click}）: 点「知道了」之后卡片没有收起`)
      const frame = await page.evaluate(() => {
        const e = document.querySelector('[data-testid="decision-frame"]')
        const b = e.getBoundingClientRect()
        return { l: +b.left.toFixed(1), t: +b.top.toFixed(1), w: +b.width.toFixed(1), h: +b.height.toFixed(1) }
      })
      check(sameBox(frame, first.frame), `${label}: 卡片收起后所在的框变了 ${JSON.stringify([first.frame, frame])}`)
      steps.push({ step: step.click, frame })
      continue
    }
    // 点下去的当下（执行中）先量一次，再等到结局出现。
    await page.waitForTimeout(150)
    const [during] = await measure(page, name)
    await page.waitForFunction(step.until, null, { timeout: 10000 }).catch(() => failures.push(`${label} 第 ${n} 步（${step.click}）: 等不到结局`))
    await page.waitForTimeout(300)
    const [after] = await measure(page, name)
    for (const [when, m] of [['执行中', during], ['结局', after]]) {
      if (!m) { failures.push(`${label} 第 ${n} 步（${step.click}）${when}: 卡片不在了`); continue }
      check(sameBox(m.card, first.card), `${label} 第 ${n} 步（${step.click}）${when}: 卡片外框变了 ${JSON.stringify([first.card, m.card])}`)
      checkCard(`${label} 第 ${n} 步（${step.click}）${when}`, m)
    }
    steps.push({ step: step.click, during: during?.card, after: after?.card })
  }
  return { before: first.card, steps }
}

try {
  for (const lang of LANGS) for (const theme of THEMES) {
    const tag = `${lang.name}-${theme}`
    const ctx = await browser.newContext({ viewport: { width: 1500, height: 1000 }, locale: lang.locale, colorScheme: theme })
    const page = await ctx.newPage()
    const consoleErrors = []
    page.on('pageerror', (e) => consoleErrors.push(String(e)))
    page.on('console', (m) => { if (m.type() === 'error' && !/Failed to load resource/.test(m.text())) consoleErrors.push(m.text()) })
    try {
      // approval-card：28 张静态卡，每张都要看得全、一样大。
      await openScene(page, sceneUrl('approval-card', lang.name, theme))
      const cards = await measure(page)
      check(cards.length >= 28, `${tag} approval-card: 只找到 ${cards.length} 张卡`)
      for (const m of cards) checkCard(`${tag} approval-card/${m.case}`, m)
      if (cards.length) checkSameSize(`${tag} approval-card`, cards)
      await page.screenshot({ path: path.join(out, `${tag}-approval-card.png`), fullPage: true })

      // decision-brief：要定的点；点开依据、补充说明前后卡片外框不变。
      await openScene(page, sceneUrl('decision-brief', lang.name, theme))
      const briefs = await measure(page)
      check(briefs.length >= 10, `${tag} decision-brief: 只找到 ${briefs.length} 张卡`)
      for (const m of briefs) checkCard(`${tag} decision-brief/${m.case}#${m.index}`, m)
      if (briefs.length) checkSameSize(`${tag} decision-brief`, briefs)
      const caseName = '1-after-three-points'
      const [folded] = await measure(page, caseName)
      const figure = page.locator(`figure[data-case="${caseName}"]`)
      for (const id of ['decision-brief-basis-toggle', 'decision-context-toggle']) {
        const toggles = figure.locator(`[data-testid="${id}"]`)
        const count = await toggles.count()
        check(count > 0, `${tag} decision-brief: 没找到 ${id}`)
        for (let i = 0; i < count; i++) await toggles.nth(i).click()
      }
      await page.waitForTimeout(300)
      const [opened] = await measure(page, caseName)
      check(!!folded && !!opened && sameBox(folded.card, opened.card), `${tag} decision-brief: 点开依据与补充说明后卡片外框变了 ${JSON.stringify([folded?.card, opened?.card])}`)
      if (opened) checkCard(`${tag} decision-brief/${caseName} 展开后`, opened)
      await page.screenshot({ path: path.join(out, `${tag}-decision-brief.png`), fullPage: true })

      // approval-flow：五个答复流程（只在浅色下走一遍，深色只换配色、不影响布局）。
      const flows = {}
      if (theme === 'light') {
        for (const name of Object.keys(FLOWS)) {
          await openScene(page, sceneUrl('approval-flow', lang.name, theme, { case: name }))
          flows[name] = await runFlow(page, `${tag} approval-flow/${name}`, name)
        }
      }
      // flow：点下去被拒，提示浮在上面；弹框填错时说明贴在输入框下面浮着。
      const parts = () => page.evaluate(() => [...document.querySelectorAll('.dc, .dc *, .apd-box, .apd-box *')].filter((e) => !e.closest('.fg-bad')).map((e) => { const b = e.getBoundingClientRect(); return [b.left, b.top, b.width, b.height].map((n) => Math.round(n)).join() }).join('|'))
      for (const [name, button, seen] of [['release-offline', 'flow-card-yes', '.toast'], ['grant-refused', 'flow-grant-allow', '.toast'], ['grant-bad', 'flow-grant-allow', '.fg-bad'], ['settle-failed', 'flow-settle-applied', '.toast']]) {
        await page.goto(sceneUrl('flow', lang.name, theme, { case: name }))
        await page.locator(`[data-testid="${button}"]:enabled`).waitFor({ timeout: 30000 })
        await page.waitForTimeout(300)
        const before = await parts()
        await page.locator(`[data-testid="${button}"]`).click()
        await page.waitForTimeout(100)
        check(before === await parts(), `${tag} flow/${name}: 执行中有内容挪了位置`)
        await page.locator(seen).first().waitFor({ timeout: 10000 })
        await page.waitForTimeout(300)
        check(before === await parts(), `${tag} flow/${name}: 提示出现后有内容挪了位置`)
        await page.screenshot({ path: path.join(out, `${tag}-flow-${name}.png`) })
      }
      for (const width of [390, 360]) for (const name of ['environment', 'many', 'release', 'confirm', 'undo', 'grant', 'grant-list']) {
        await page.setViewportSize({ width, height: 844 })
        await page.goto(sceneUrl('flow', lang.name, theme, { case: name }))
        await page.locator(name.startsWith('grant') ? '[data-testid="flow-grant-dialog"] li' : '.fd-foot').first().waitFor({ timeout: 30000 })
        const wide = await page.evaluate(() => [document.documentElement, ...document.querySelectorAll('.dc, .fd-body, .fd-foot, .fd-foot *, .apd-box')].some((e) => e.scrollWidth > e.clientWidth + 1))
        const usable = await page.evaluate(() => {
          document.querySelector('.fd-body')?.scrollTo(0, 9999)
          const [card, due] = ['.dc', '.fd-faint'].map((s) => document.querySelector(s)?.getBoundingClientRect())
          return [...document.querySelectorAll('.fd-btns button')].map((e) => e.getBoundingClientRect()).filter((b) => b.height >= 44 && b.left >= Math.max(0, card.left) && b.right <= Math.min(innerWidth, card.right) && b.top >= 0 && b.bottom <= Math.min(innerHeight, card.bottom) && due?.height > 0 && (due.bottom <= b.top || due.right <= b.left)).length
        })
        check(!wide && usable === (name.startsWith('grant') ? 0 : 2), `${tag} flow/${name} ${width}: 横向溢出，或两个按钮没有都完整可点（${usable}）`)
        await page.screenshot({ path: path.join(out, `${tag}-flow-${name}-${width}.png`) })
      }
      const cut = () => page.evaluate(() => [...document.querySelectorAll('.fd-rows > div, .fd-text, .fd-foot, .fd-foot *')].filter((e) => { const b = e.getBoundingClientRect(); const box = (e.closest('.fd-body') ?? e.closest('.dc')).getBoundingClientRect(); return !b.height || b.top < box.top - 1 || b.bottom > box.bottom + 1 }).map((e) => e.dataset.row || e.className).join())
      for (const width of [1500, 390]) for (const [name, more] of [['environment', 'spend'], ['release', 'diff'], ['confirm'], ['undo']]) {
        await page.setViewportSize({ width, height: 844 })
        await page.goto(sceneUrl('flow', lang.name, theme, { case: name }))
        await page.locator('.fd-foot').waitFor({ timeout: 30000 })
        const [hidden, before] = [await cut(), await parts()]
        await page.screenshot({ path: path.join(out, `${tag}-card-${name}-${width}.png`) })
        if (more) await page.locator(`[data-testid="flow-card-${more}"]`).click()
        if (more) await page.locator('.fd-more li').first().waitFor({ timeout: 10000 })
        await page.waitForTimeout(300)
        check(!hidden && !await cut() && before === await parts(), `${tag} flow/${name} ${width}: 有行或按钮没完整显示（${hidden}），或展开后挪了位置`)
        if (more) await page.screenshot({ path: path.join(out, `${tag}-card-${name}-${width}-open.png`) })
      }
      // 处理弹框：换成最新状态后，弹框和还在的按钮都在原处；没有横向溢出，按钮都在框里。
      const kept = () => page.evaluate(() => [...document.querySelectorAll('.apd-box, .fs-judge *, [data-testid="flow-settle-close"]')].map((e) => { const b = e.getBoundingClientRect(); return [b.left, b.top, b.width, b.height].map((n) => Math.round(n)).join() }).join('|'))
      for (const width of [1500, 390]) for (const name of ['settle-conflict', 'settle-cleanup', 'settle-console', 'settle-none']) {
        await page.setViewportSize({ width, height: 844 })
        await page.goto(sceneUrl('flow', lang.name, theme, { case: name }))
        await page.locator('[data-testid="flow-settle-close"]').waitFor({ timeout: 30000 })
        const before = await kept()
        if (name === 'settle-conflict') { await page.locator('[data-testid="flow-settle-applied"]:enabled').click(); await page.locator('.toast').first().waitFor({ timeout: 10000 }) }
        const wide = await page.evaluate(() => [...document.querySelectorAll('.apd-box, .fs-body, .fs-acts, .fs-acts button')].some((e) => e.scrollWidth > e.clientWidth + 1))
        check(!wide && before === await kept(), `${tag} flow/${name} ${width}: 横向溢出，或换内容后按钮挪了位置`)
        await page.screenshot({ path: path.join(out, `${tag}-${name}-${width}.png`) })
      }
      // 连接账号确认卡：390 / 360 宽时动作按钮至少 44px 高，完整落在卡片与视口内，页面不横向溢出。
      for (const width of [390, 360]) {
        await page.setViewportSize({ width, height: 844 })
        await openScene(page, sceneUrl('connect', lang.name, theme, { case: 'card' }))
        await page.locator('[data-testid="ops-call-connect"]').waitFor({ timeout: 30000 })
        const m = await page.evaluate(() => {
          const card = document.querySelector('[data-testid="decision-card"]')
          const box = (e) => { const b = e.getBoundingClientRect(); return { l: b.left, t: b.top, r: b.right, b: b.bottom, h: b.height, w: b.width } }
          const c = box(card)
          const buttons = [...card.querySelectorAll('.dc-opt')].map(box)
          return { c, buttons, overflow: card.scrollWidth - card.clientWidth, doc: document.documentElement.scrollWidth - innerWidth }
        })
        check(m.buttons.length === 2 && m.buttons.every((b) => b.h >= 44 - 0.5 && b.l >= m.c.l - 1 && b.r <= m.c.r + 1 && b.t >= m.c.t - 1 && b.b <= m.c.b + 1), `${tag} connect card ${width}: 按钮高度不足 44 或超出卡片 ${JSON.stringify(m)}`)
        check(m.overflow <= 1 && m.doc <= 1, `${tag} connect card ${width}: 横向溢出 ${m.overflow}/${m.doc}`)
        await page.screenshot({ path: path.join(out, `${tag}-connect-card-${width}.png`) })
      }
      check(consoleErrors.length === 0, `${tag}: 控制台有报错 ${JSON.stringify(consoleErrors.slice(0, 3))}`)
      results.push({ tag, approvalCards: cards.length, briefCards: briefs.length, brief: { folded: folded?.card, opened: opened?.card }, flows })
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
console.log(`decision-card-geometry: ${results.length} 组全部通过`)
