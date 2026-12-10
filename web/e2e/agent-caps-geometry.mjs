// 能力来自后台的两个设置页几何门：自动问候（三态）与默认审批（档位叫法）。
// 真浏览器里在 dev 夹具页（e2e/new-work.html?c=sayhi|approval）上量：
//   · 自动问候：提供的可开、明确不提供的说原因并禁开、没说的先不能新开但已开的关得掉；
//   · 默认审批：下拉里的档位叫法来自后台给的类别，页面上没有档位原名；
//   · 弹出一条浮层提示前后，页面里每个块的位置与大小都不变（提示不占位）；
//   · 说明文字最后一行不是孤零零一个字；无横向溢出。
// 运行：BASE_URL、PLAYWRIGHT_CORE_MODULE、GATE_OUT（输出目录）。有断言失败时退出码为 1，失败清单与截图在 GATE_OUT。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5761'
const out = path.resolve(process.env.GATE_OUT || 'agent-caps-gate')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
const failures = []
const check = (ok, msg) => { if (!ok) failures.push(msg) }

// 送进页面执行，必须自包含：页面里每个块（带 data-testid 的元素与各卡片、行）的位置与大小。
const measure = () => [...document.querySelectorAll('[data-testid], .sh-card, .sh-agent, .ap-row')]
  .filter((e) => !e.closest('[data-testid="toast"]') && !e.closest('[data-testid="toast-host"]'))
  .map((e) => { const b = e.getBoundingClientRect(); return [e.getAttribute('data-testid') || e.className, +b.left.toFixed(1), +(b.top + scrollY).toFixed(1), +b.width.toFixed(1), +b.height.toFixed(1)] })
// 每段说明文字最后一行的字数（孤字检查）：逐字取矩形，数落在最后一行的字。
const lastLineChars = (sel) => [...document.querySelectorAll(sel)].map((e) => {
  const w = document.createTreeWalker(e, NodeFilter.SHOW_TEXT)
  const tops = []
  for (let n = w.nextNode(); n; n = w.nextNode()) {
    const text = n.textContent
    for (let i = 0; i < text.length; i++) {
      if (/\s/.test(text[i])) continue
      const r = document.createRange(); r.setStart(n, i); r.setEnd(n, i + 1)
      const b = r.getBoundingClientRect(); if (b.width) tops.push(Math.round(b.top))
    }
  }
  const last = Math.max(...tops)
  return { text: e.textContent.trim().slice(0, 24), lines: new Set(tops).size, last: tops.filter((t) => t === last).length }
})

for (const lang of ['zh', 'en']) {
  for (const viewport of [{ width: 1280, height: 800 }, { width: 390, height: 844 }]) {
    for (const c of ['sayhi', 'approval']) {
      const label = `${c}/${lang}/${viewport.width}`
      const page = await browser.newPage({ viewport, locale: lang === 'zh' ? 'zh-CN' : 'en-US' })
      const errors = []
      page.on('pageerror', (e) => errors.push(e.message))
      try {
        await page.goto(`${origin}/e2e/new-work.html?c=${c}&lang=${lang}`)
        await page.locator(c === 'sayhi' ? '[data-testid^="say-hi-policy-PC-A-"]' : '[data-testid^="approval-PC-A-"]').first().waitFor({ timeout: 30000 })
        await page.evaluate(() => document.fonts.ready)
        const before = await page.evaluate(measure)
        await page.screenshot({ path: path.join(out, `${label.replaceAll('/', '-')}-before.png`), fullPage: true })

        if (c === 'sayhi') {
          const row = (agent) => page.locator(`[data-testid="say-hi-policy-PC-A-${agent}"]`)
          const note = (agent) => page.locator(`[data-testid="say-hi-not-offered-PC-A-${agent}"]`)
          check(await row('codex').locator('input').isEnabled(), `${label}: 声明提供的开关应可开`)
          check((await note('codex').count()) === 0, `${label}: 声明提供的不该有说明`)
          check(await row('claude').locator('input').isDisabled(), `${label}: 明确不提供的开关应禁开`)
          check(/订阅外费用|outside the subscription/.test(await note('claude').innerText()), `${label}: 明确不提供的要说原因`)
          check((await note('opencode').count()) === 1 && (await row('opencode').locator('input').isEnabled()), `${label}: 没说的要有说明，已开着的仍可关`)
          check(!(await page.locator('body').innerText()).match(/billing_risk|sayHi\./), `${label}: 页面露出了内部码或文案键`)
        } else {
          await page.locator('[data-testid="approval-sel-PC-A-claude"]').click()
          const options = (await page.locator('[role="option"]').allInnerTexts()).join('|')
          check(lang === 'zh' ? /自动接受改动/.test(options) && /全部放行/.test(options) : /accept/i.test(options) && /allow/i.test(options), `${label}: 档位叫法没有取自后台给的类别：${options}`)
          check(!/acceptEdits|bypassPermissions/.test(options), `${label}: 下拉里露出了档位原名：${options}`)
          await page.keyboard.press('Escape')
        }

        // 弹出一条浮层提示：前后页面里每个块的位置与大小都不变。
        await page.evaluate(async () => { const { toast } = await import('/src/composables/useToast.ts'); toast('已保存', 2500, 'info') })
        await page.locator('[data-testid="toast"]').first().waitFor({ timeout: 10000 })
        await page.waitForTimeout(300)
        const during = await page.evaluate(measure)
        await page.screenshot({ path: path.join(out, `${label.replaceAll('/', '-')}-during.png`), fullPage: true })
        check(JSON.stringify(during) === JSON.stringify(before), `${label}: 提示出现时页面内容挪动了`)
        await page.locator('[data-testid="toast"]').first().waitFor({ state: 'detached', timeout: 15000 })
        const after = await page.evaluate(measure)
        check(JSON.stringify(after) === JSON.stringify(before), `${label}: 提示消失后页面内容没有回到原位`)

        // 孤字：说明文字（多行的）最后一行至少两个字；无横向溢出。
        for (const r of await page.evaluate(lastLineChars, '.sh-not-offered, .sh-lead, .sh-note, .ap-note')) check(r.lines < 2 || r.last >= 2, `${label}: 「${r.text}…」最后一行只有一个字`)
        check(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), `${label}: 出现横向滚动`)
      } catch (error) {
        failures.push(`${label}: ${error.message}`)
        await page.screenshot({ path: path.join(out, `error-${label.replaceAll('/', '-')}.png`) }).catch(() => undefined)
      }
      check(errors.length === 0, `${label}: 页面有脚本错误 ${errors.join(' | ')}`)
      await page.close()
    }
  }
}
await browser.close()
await writeFile(path.join(out, 'assertions.json'), `${JSON.stringify({ passed: failures.length === 0, failures }, null, 2)}\n`)
console.log(JSON.stringify({ passed: failures.length === 0, failures }, null, 2))
if (failures.length) process.exitCode = 1
