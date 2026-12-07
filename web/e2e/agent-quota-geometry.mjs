// 额度芯片几何门：真浏览器里依次切换 有读数 / 余额 / 余额用完 / 不提供 / 只在点刷新时读 五种状态，
// 芯片所在行的其它元素、对话列表与输入框的位置与高度前后不变；展开浮层也不挤动它们（浮层不进文档流）。
// 在 dev mock 页上运行：BASE_URL、PLAYWRIGHT_CORE_MODULE、GATE_OUT（输出目录）。有断言失败时退出码为 1。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5762'
const out = path.resolve(process.env.GATE_OUT || 'agent-quota-gate')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true })
const failures = []
const check = (ok, msg) => { if (!ok) failures.push(msg) }

const nowSec = () => Math.round(Date.now() / 1000)
// 按顺序切换：不提供 / 点刷新才读 这两态在前一态不是读数时才不会被「保留旧值」顶掉，所以排在余额之后、用完之后的「不提供」之前清空读数。
const STATES = [
  { name: 'value', text: '每周', resp: () => ({ buckets: [{ windows: [{ source: 'weekly', windowDurationMins: 10080, usedPercent: 40, resetsAt: nowSec() + 4 * 86400 }] }] }) },
  { name: 'balance', text: '余额 ¥12.34', resp: () => ({ buckets: null, balances: [{ currency: 'CNY', amount: '12.34' }] }) },
  { name: 'balanceOut', text: '余额已用完', resp: () => ({ buckets: null, balances: [{ currency: 'CNY', amount: '0.00', exhausted: true }] }) },
  { name: 'unsupported', text: '无额度信息', resp: () => ({ status: 'unsupported', errorCode: 'agent_quota_not_exported', buckets: null, fetchedAtMs: null }) },
  { name: 'manual', text: '点刷新查看额度', resp: () => ({ status: 'unavailable', errorCode: 'refresh_on_request', buckets: null, fetchedAtMs: null }) },
]

// 量「其它元素」：芯片所在行的其它子元素（上下位置与高度；芯片宽度变了，左右可以跟着让）、对话列表、输入框（整块位置与大小）。
const measure = (page) => page.evaluate(() => {
  const rect = (e) => { const b = e.getBoundingClientRect(); return { l: +b.left.toFixed(1), t: +b.top.toFixed(1), w: +b.width.toFixed(1), h: +b.height.toFixed(1) } }
  const chip = document.querySelector('[data-testid="companion-quota"]')
  const row = chip?.parentElement
  const full = (sel) => { const e = document.querySelector(sel); return e ? rect(e) : null }
  return {
    chip: chip ? rect(chip) : null,
    rowKids: row ? [...row.children].filter((e) => e !== chip).map((e) => { const r = rect(e); return { t: r.t, h: r.h } }) : [],
    rowCount: row ? row.children.length : 0,
    scroll: full('[data-testid="chat-scroll"]'),
    composer: full('[data-testid="chat-composer"]'),
  }
})

for (const viewport of [{ width: 1440, height: 900 }, { width: 390, height: 844 }]) {
  const label = `${viewport.width}x${viewport.height}`
  const page = await browser.newPage({ viewport, locale: 'zh-CN' })
  try {
    const url = new URL('/actions', origin)
    url.search = new URLSearchParams({ mock: '1', task: 'task:t_login', session: 's_lead', quotaDemo: 'normal' })
    await page.goto(url.href)
    const composer = page.getByTestId('chat-composer')
    const easy = page.getByTestId('uimode-pick-easy')
    const toChat = page.getByTestId('stage-to-chat')
    const more = page.getByTestId('stage-more')
    await composer.or(easy).or(toChat).or(more).first().waitFor({ timeout: 30000 })
    if (await easy.isVisible()) await easy.click()
    if (!(await composer.isVisible()) && (await more.isVisible())) await more.click()
    if (await toChat.isVisible()) await toChat.click()
    await composer.waitFor({ timeout: 30000 })
    await page.evaluate(() => document.fonts.ready)
    const chip = page.getByTestId('companion-quota')
    let base = null
    for (const st of STATES) {
      // 经芯片自己的「刷新」取一份换过的回包（mock 在点刷新后约 0.9 秒回包）。
      await page.evaluate((r) => { window.__KITE_MOCK_AGENT_QUOTA__ = r }, st.resp())
      await chip.waitFor({ timeout: 30000 })
      await page.getByTestId('companion-quota-toggle').click()
      await page.getByTestId('companion-quota-refresh').click()
      await page.getByTestId('companion-quota-text').filter({ hasText: st.text }).waitFor({ state: 'attached', timeout: 10000 })
      const open = await measure(page)
      const inFlow = await page.evaluate(() => !!document.querySelector('[data-testid="companion-quota"] [data-testid="companion-quota-pop"]'))
      await page.screenshot({ path: path.join(out, `${label}-${st.name}-open.png`) })
      await page.keyboard.press('Escape')
      await page.waitForTimeout(300)
      const closed = await measure(page)
      check(!inFlow, `${label} ${st.name}: 浮层插进了芯片所在的文档流`)
      base ??= closed
      for (const [tag, m] of [['收起', closed], ['展开', open]]) {
        check(m.rowCount === base.rowCount, `${label} ${st.name} ${tag}: 芯片所在行的子元素数变了 ${base.rowCount} → ${m.rowCount}`)
        check(JSON.stringify(m.rowKids) === JSON.stringify(base.rowKids), `${label} ${st.name} ${tag}: 标题行其它元素的上下位置或高度变了 ${JSON.stringify([base.rowKids, m.rowKids])}`)
        check(JSON.stringify(m.scroll) === JSON.stringify(base.scroll), `${label} ${st.name} ${tag}: 对话列表位置或大小变了`)
        check(JSON.stringify(m.composer) === JSON.stringify(base.composer), `${label} ${st.name} ${tag}: 输入框位置或大小变了`)
      }
    }
  } catch (error) {
    failures.push(`${label}: ${error.message}`)
  } finally {
    await page.close()
  }
}
await browser.close()
await writeFile(path.join(out, 'assertions.json'), `${JSON.stringify({ passed: failures.length === 0, failures }, null, 2)}\n`)
console.log(JSON.stringify({ passed: failures.length === 0, failures }, null, 2))
if (failures.length) process.exitCode = 1
