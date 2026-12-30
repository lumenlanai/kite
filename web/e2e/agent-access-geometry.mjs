// 设置 · 智能体接入的几何门：手工创建、结果、改名、撤销四个弹框；窄屏下另量「等你决定」里跨电脑授权卡的按钮。示例数据（?mock=1&state=filled）。
// 用法：pnpm dev --host 127.0.0.1 --port 5761 --strictPort & ，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5761 GATE_OUT=<目录> node e2e/agent-access-geometry.mjs
import { mkdir } from 'node:fs/promises'
import path from 'node:path'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const base = (process.env.BASE_URL || 'http://127.0.0.1:5761').replace(/\/+$/, '')
const out = path.resolve(process.env.GATE_OUT || 'agent-access-gate')
await mkdir(out, { recursive: true })
const failures = []
let checks = 0
const check = (ok, msg) => (checks++, ok || failures.push(msg))
const T = (id) => `[data-testid="${id}"]`
const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage'] })

const SIZES = { desktop: { width: 1366, height: 860 }, phone: { width: 390, height: 844 } }
for (const [size, viewport] of Object.entries(SIZES)) for (const [theme, lang] of [['light', 'zh'], ['dark', 'en']]) {
  const tag = `${size}/${theme}/${lang}`
  console.log(`· ${tag}`)
  const context = await browser.newContext({ viewport, colorScheme: theme, locale: lang === 'zh' ? 'zh-CN' : 'en-US' })
  await context.addInitScript(([th, lg]) => { localStorage.setItem('kite.theme', th); localStorage.setItem('kite.lang', lg) }, [theme, lang])
  const page = await context.newPage()
  page.setDefaultTimeout(30_000)
  const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${size}-${theme}-${lang}.png`) })
  const box = (sel) => page.locator(sel).first().boundingBox()
  // 元素中心点上最上面的就是它自己：可见、没被遮住。
  const onTop = (sel) => page.locator(sel).first().evaluate((el) => { const r = el.getBoundingClientRect(); return r.bottom <= innerHeight + 0.5 && r.top >= 0 && el.contains(document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2)) })
  const noOverflow = async (where) => check(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth && [...document.querySelectorAll('.rds-body, .agent-auth')].every((e) => e.scrollWidth <= e.clientWidth + 1)), `${tag} ${where} 横向溢出`)
  try {
    await page.goto(`${base}${size === 'phone' ? '/settings/agents?' : '/?settings=agents&'}mock=1&state=filled`)
    await page.locator(T('agent-list')).waitFor({ timeout: 60_000 })
    await page.locator(T('agent-create')).click()
    await page.locator(T('agent-name')).fill('Demo')
    await page.waitForTimeout(400)
    await page.locator('.rds-body').evaluate((e) => (e.scrollTop = 0))
    check(await page.locator('.rds-body').evaluate((e) => e.scrollHeight > e.clientHeight), `${tag} 权限多时弹框内容区应当可滚动`)
    check(await onTop(T('agent-generate')), `${tag} 滚动在顶部时看不到提交按钮`)
    await shot('create')
    await page.locator('.rds-body').evaluate((e) => (e.scrollTop = e.scrollHeight))
    check(await onTop(T('agent-generate')), `${tag} 滚到底时看不到提交按钮`)
    await noOverflow('创建弹框')
    await page.locator(T('agent-generate')).click()
    await page.locator(T('agent-key')).waitFor()
    await page.waitForTimeout(400)
    check(!(await page.content()).includes('example-for-layout-only'), `${tag} 缩略状态页面里有完整密钥`)
    const colors = await page.locator(T('agent-once')).evaluate((el) => { const of = (name) => { const i = document.createElement('i'); i.style.color = `var(${name})`; el.append(i); const c = getComputedStyle(i).color; i.remove(); return c }; return [getComputedStyle(el).color, of('--gold-ink'), of('--verm-ink')] })
    check(colors[0] === colors[1] && colors[0] !== colors[2], `${tag} 「只显示一次」不是警告色：${colors}`)
    const heights = []
    for (const id of [0, 1, 2]) {
      await page.locator(`[data-client="${id}"]`).click()
      heights.push((await box(T('agent-dialog'))).height)
      await shot(`result-${id}`)
    }
    check(Math.max(...heights) - Math.min(...heights) <= 0.5, `${tag} 切客户端弹框高度跳动：${heights}`)
    const mid = async (sel) => { const b = await box(sel); return b.y + b.height / 2 }
    for (const sel of ['.aa-step:first-child .aa-box', `${T('agent-panel-2')} .aa-box`]) {
      const [a, b] = [await mid(`${sel} code`), await mid(sel)]
      check(Math.abs(a - b) <= 1, `${tag} ${sel} 单行内容没有垂直居中：${a} / ${b}`)
    }
    await noOverflow('结果弹框')
    await page.keyboard.press('Escape')
    await page.locator(T('agent-lose-key')).waitFor()
    check(await onTop(`${T('agent-lose-key')} .cd-cancel`) && await onTop(`${T('agent-lose-key')} .cd-confirm`), `${tag} 关闭确认框被挡住`)
    await shot('lose-key')
    await page.keyboard.press('Escape')
    await page.locator(T('agent-lose-key')).waitFor({ state: 'detached' })
    // 没有剪贴板接口时走兜底复制：弹框里也要真的复制到完整密钥。
    await page.evaluate(() => { Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true }); document.addEventListener('copy', () => { window.copiedText = document.activeElement?.value }) })
    await page.locator('.aa-step:first-child .copy-btn').click()
    check(await page.evaluate(() => window.copiedText) === 'example-for-layout-only', `${tag} 弹框里兜底复制没有复制到密钥`)
    await page.locator(T('toast')).filter({ hasText: lang === 'zh' ? '已复制' : 'Copied' }).waitFor()
    await page.waitForTimeout(300) // 等浮层淡入完再截
    await shot('copied')
    await page.locator(T('agent-done')).click()
    await page.locator(T('agent-dialog')).waitFor({ state: 'detached' })
    // 操作结果是浮层提示：出现前后列表各行原地不动。
    const rows = () => page.locator('.aa-item').evaluateAll((els) => JSON.stringify(els.map((e) => { const r = e.getBoundingClientRect(); return [r.x, r.y, r.width, r.height].map(Math.round) })))
    const unmoved = async (what, act) => { await page.locator(T('toast')).first().waitFor({ state: 'detached' }); const before = await rows(); await act(); await page.locator(T('toast')).last().waitFor(); check(before === await rows(), `${tag} ${what}提示出现后列表挪了位：${before} → ${await rows()}`) }
    await page.locator('.aa-acts button').first().click()
    await page.locator(`${T('agent-rename')} input`).fill('Demo 2')
    check(await onTop(T('agent-rename-save')), `${tag} 改名弹框的保存按钮被挡住`)
    await shot('rename')
    await noOverflow('改名弹框')
    await unmoved('改名', () => page.locator(T('agent-rename-save')).click())
    await page.locator('.aa-acts button').nth(1).click()
    check(await onTop(`${T('agent-revoke')} .cd-confirm`), `${tag} 撤销确认框被挡住`)
    await shot('revoke')
    await noOverflow('撤销弹框')
    await unmoved('撤销', () => page.locator(`${T('agent-revoke')} .cd-confirm`).click())
    await page.goto(`${base}/agent-auth?mock=1`)
    await page.locator('.decisions .primary').waitFor()
    await shot('agent-auth')
    check(await onTop('.decisions .primary') || size === 'desktop' && await page.locator('.decisions .primary').scrollIntoViewIfNeeded().then(() => onTop('.decisions .primary')), `${tag} 授权页「允许」按钮看不到或被遮挡`)
    await noOverflow('授权页')
    // 窄屏的跨电脑授权卡：放不下就整个按钮换行，每个按钮的字都在一行里，不伸出卡片。
    if (size === 'phone') for (const [access, id] of [['shell', 'az_shell'], ['attach', 'at_attach']]) {
      await page.goto(`${base}/?dialog=waiting&dialogFocus=decision:${id}&mock=1&access=${access}`)
      const card = page.locator(`${T('waiting-deck-top')} [data-decision-id="${id}"]`)
      await card.waitFor()
      await page.waitForTimeout(400)
      const buttons = await card.evaluate((el) => {
        const outer = el.getBoundingClientRect()
        return [...el.querySelectorAll('.ac-foot .ac-btn')].map((b) => {
          const range = document.createRange()
          range.selectNodeContents(b)
          const r = b.getBoundingClientRect()
          // 同一行里的几段文字顶边相近，按行归并。
          const tops = [...range.getClientRects()].filter((x) => x.width > 0).map((x) => x.top)
          const lines = tops.sort((x, y) => x - y).filter((top, i) => i === 0 || top - tops[i - 1] > 4).length
          return { text: b.textContent.trim(), lines, inside: r.left >= outer.left && r.right <= outer.right && r.bottom <= outer.bottom + 0.5 && b.scrollWidth <= b.clientWidth + 1 }
        })
      })
      await shot(`access-card-${access}`)
      check(buttons.length === 3, `${tag} 授权卡 ${access} 应有三个按钮：${JSON.stringify(buttons)}`)
      for (const b of buttons) {
        check(b.lines === 1, `${tag} 授权卡 ${access}「${b.text}」的字断成了 ${b.lines} 行`)
        check(b.inside, `${tag} 授权卡 ${access}「${b.text}」伸出了卡片或装不下`)
      }
    }
  } catch (error) {
    failures.push(`${tag} 脚本异常：${String(error.message).slice(0, 400)}`)
    await shot('error').catch(() => undefined)
  }
  await context.close()
}
await browser.close()
console.log(`几何门：${checks} 条断言，${failures.length} 条失败`)
failures.forEach((f) => console.log(`  ✗ ${f}`))
process.exit(failures.length ? 1 : 0)
