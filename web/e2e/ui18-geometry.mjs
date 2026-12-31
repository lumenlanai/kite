// 时区提示、关于页与成员页头的几何门（真浏览器，dev mock 页）：
//   · 时区不一致的气泡出现与收起前后，自动弹框里各段、各行的位置与高度不变；「更改时区」选新时区前后弹框不变高；
//   · 成员页头放上额度与上下文前后，页头高度与名字左边界不变，两者不压到名字；
//   · 对话输入框旁的权限：各状态、浮层、确认与结果出现前后，输入框、发送按钮、对话流不动；
//   · 对话与新建两处输入框（含「@」提及）选中的字看得清，选中前后输入框不变；
//   · 390 宽操作记录：表头与内容行同列；通知落到的 /trust?section=audit 看得全事情与结果；
//   · 390 宽没有横向溢出。设备时区固定为洛杉矶，账号时区由 mockTz 给出。
// 环境变量：BASE_URL、PLAYWRIGHT_CORE_MODULE、GATE_OUT（输出目录）。有断言失败时退出码为 1。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5762'
const out = path.resolve(process.env.GATE_OUT || 'ui18-gate')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true })
const failures = []
const check = (ok, msg) => { if (!ok) failures.push(msg) }
const same = (a, b, msg) => check(JSON.stringify(a) === JSON.stringify(b), `${msg} ${JSON.stringify([a, b])}`)

const rects = (page, sel) => page.evaluate((s) => [...document.querySelectorAll(s)].map((e) => {
  const b = e.getBoundingClientRect()
  return { l: +b.left.toFixed(1), t: +b.top.toFixed(1), w: +b.width.toFixed(1), h: +b.height.toFixed(1) }
}), sel)
const overflow = (page, sel) => page.evaluate((s) => [document.documentElement, ...document.querySelectorAll(s)].some((e) => e.scrollWidth > e.clientWidth + 1), sel)

async function run(name, { width, lang = 'zh-CN', theme = 'light' }, url, body) {
  const label = `${name}-${width}-${lang.slice(0, 2)}-${theme}`
  const page = await browser.newPage({ viewport: { width, height: width === 390 ? 844 : 900 }, locale: lang, timezoneId: 'America/Los_Angeles', colorScheme: theme })
  page.setDefaultTimeout(30000)
  const errors = []
  page.on('pageerror', (e) => errors.push(e.message))
  try {
    // 下游构建写入的两个版本号：dev 下是页面全局变量，抢先定住。
    await page.addInitScript(() => {
      for (const [k, v] of [['__APP_VERSION__', 'v0.54.9'], ['__KITE_CORE_VERSION__', 'v0.49.18']]) Object.defineProperty(window, k, { get: () => v, set() {}, configurable: true })
    })
    await page.goto(new URL(url, origin).href)
    await body(page, label)
    check(!errors.length, `${label}: 页面报错 ${errors.join('；')}`)
  } catch (error) {
    failures.push(`${label}: ${error.message}`)
    await page.screenshot({ path: path.join(out, `${label}-failed.png`) }).catch(() => {})
  } finally {
    await page.close()
  }
}
const shot = (page, label) => page.screenshot({ path: path.join(out, `${label}.png`) })
// 手机宽度的操作记录。两个入口：/audit 与通知落到的 /trust?section=audit。
async function auditNarrow() {
  for (const url of ['/audit', '/trust?section=audit']) {
    await run(url === '/audit' ? 'audit' : 'audit-trust', { width: 390 }, url, async (page, label) => {
      await page.locator('[data-testid="audit-record"] .au-what').first().waitFor()
      const cell = (row, sel) => page.locator(row).first().locator(sel).boundingBox()
      const head = { what: await cell('.au-row-head', ':scope > :nth-child(3)'), result: await cell('.au-row-head', '.au-right') }
      const body = { what: await cell('[data-testid="audit-record"]', '.au-what'), result: await cell('[data-testid="audit-record"]', '.au-right') }
      const mid = (b) => b.y + b.height / 2
      if (url === '/audit') {
        check(Math.abs(head.what.x - body.what.x) < 1 && Math.abs(head.result.x - body.result.x) < 1 && Math.abs(mid(head.what) - mid(head.result)) < 4,
          `${label}: 表头与内容行不同列 ${JSON.stringify([head, body])}`)
      } else {
        check(body.what.width >= 180 && body.result.x + body.result.width <= 390, `${label}: 事情或结果看不全 ${JSON.stringify(body)}`)
      }
      check(!(await overflow(page, '.au-page')), `${label}: 横向溢出`)
      await shot(page, label)
    })
  }
}
async function pickMode(page, target) {
  const easy = page.getByTestId('uimode-pick-easy')
  await target.or(easy).first().waitFor()
  if (await easy.isVisible()) await easy.click()
  await target.waitFor()
  await page.evaluate(() => document.fonts.ready)
}

const VIEWS = [{ width: 1440 }, { width: 390 }, { width: 1440, lang: 'en-US', theme: 'dark' }, { width: 390, lang: 'en-US', theme: 'dark' }]
for (const view of VIEWS) {
  await run('timezone-form', view, '/automations?mock=1&mockTz=UTC', async (page, label) => {
    const add = page.getByTestId('bots-new')
    await pickMode(page, add)
    await add.click()
    const tip = page.getByTestId('timezone-mismatch')
    await tip.waitFor()
    await page.waitForTimeout(300)
    const PARTS = '.gm-box, .bf-sec, .bf-row, .bf-trig, .bf-tz, .bf-tzb'
    const withTip = await rects(page, PARTS)
    check(withTip.length > 6, `${label}: 没量到弹框里的各段`)
    await shot(page, label)
    await page.getByTestId('timezone-mismatch-keep').click()
    await tip.waitFor({ state: 'hidden' })
    same(await rects(page, PARTS), withTip, `${label}: 气泡收起前后位置或高度变了`)
    check(!(await overflow(page, '.bf')), `${label}: 自动弹框横向溢出`)

    await page.getByTestId('bot-form-tz-change').click()
    await page.getByTestId('timezone-dialog').waitFor()
    const BOX = '.gm-box:has([data-testid="timezone-dialog"])'
    const before = await rects(page, BOX)
    await page.getByTestId('timezone-here').click()
    await page.getByTestId('timezone-effect').locator('li').first().waitFor()
    await page.waitForTimeout(200)
    same(await rects(page, BOX), before, `${label}: 选了新时区后弹框大小或位置变了`)
    check(!(await overflow(page, '[data-testid="timezone-dialog"]')), `${label}: 更改时区弹框横向溢出`)
    await shot(page, `${label}-dialog`)
    // Esc 只收最上面这一层。
    await page.keyboard.press('Escape')
    await page.getByTestId('timezone-dialog').waitFor({ state: 'hidden' })
    check(await page.getByTestId('bot-form-tz-change').isVisible(), `${label}: Esc 把自动弹框也关了`)
  })

  await run('settings-timezone', view, '/automations?mock=1&mockTz=UTC&settings=appearance', async (page, label) => {
    const change = page.getByTestId('settings-timezone-change')
    await pickMode(page, change)
    await change.scrollIntoViewIfNeeded()
    await page.waitForTimeout(400)
    check(!(await overflow(page, '[data-testid="settings-timezone"]')), `${label}: 时区一组横向溢出`)
    await shot(page, label)
    await change.click()
    await page.getByTestId('timezone-dialog').waitFor()
    await page.keyboard.press('Escape')
    await page.getByTestId('timezone-dialog').waitFor({ state: 'hidden' })
    check(await change.isVisible(), `${label}: Esc 把设置弹框也关了`)
  })

  await run('about', view, '/automations?mock=1&settings=about', async (page, label) => {
    const core = page.getByTestId('core-version')
    await pickMode(page, core)
    await page.waitForTimeout(400)
    const zh = label.includes('-zh-')
    same([(await page.getByTestId('console-version').innerText()).trim(), (await core.innerText()).trim()], zh ? ['云鸢 v0.54.9', '基于开源核心 v0.49.18'] : ['Kite v0.54.9', 'Built on open-source core v0.49.18'], `${label}: 版本文字不对`)
    check(!(await overflow(page, '[data-testid="settings-about"]')), `${label}: 关于页横向溢出`)
    await shot(page, label)
  })

  await run('member-head', view, `/actions?${new URLSearchParams({ mock: '1', task: 'task:t_login', session: 's_w2', quotaDemo: 'normal' })}`, async (page, label) => {
    const context = page.getByTestId('companion-context')
    await pickMode(page, context)
    await page.waitForTimeout(1500)
    const HEAD = '[data-testid="companion-head"]'
    const parts = async () => ({ head: await rects(page, HEAD), name: (await rects(page, '[data-testid="companion-head-title"]')).map((r) => ({ l: r.l, t: r.t, h: r.h })), buttons: (await rects(page, '.ch-btn')).map((r) => ({ t: r.t, h: r.h })) })
    const now = await parts()
    const [name] = await rects(page, '[data-testid="companion-head-title"]')
    const [metrics] = await rects(page, '[data-testid="companion-metrics"]')
    const [head] = await rects(page, HEAD)
    check(await page.getByTestId('companion-quota').isVisible(), `${label}: 成员页头没有额度`)
    check(metrics.l >= name.l + name.w, `${label}: 额度与上下文压到名字 ${JSON.stringify([name, metrics])}`)
    check(metrics.l + metrics.w <= head.l + head.w, `${label}: 额度与上下文超出页头 ${JSON.stringify([head, metrics])}`)
    check(!(await overflow(page, HEAD)), `${label}: 页头横向溢出`)
    await shot(page, label)
    // 改前 = 没有额度与上下文、名字不让位。
    await page.addStyleTag({ content: '.ch-metrics{display:none!important}.ch .ch-title{padding-right:0!important}' })
    same(await parts(), now, `${label}: 放上额度与上下文前后，页头高度、名字左边界或按钮行变了`)
  })
}
// 对话中的权限：盾牌、浮层、确认、结果出现前后，输入框、发送按钮与对话流都不动；申请卡不横向溢出。
for (const view of [...VIEWS, { width: 1440, theme: 'dark' }, { width: 390, theme: 'dark' }]) {
  const url = (o) => `/actions?${new URLSearchParams({ mock: '1', task: 'task:t_login', session: 's_lead', permDemo: 'none', ...o })}`
  await run('permission', view, url({ opsEligible: '1', chatDemo: 'claude-run-row-hold' }), async (page, label) => {
    const composer = page.getByTestId('chat-composer')
    const chip = page.getByTestId('chat-permission')
    const [toChat, more] = [page.getByTestId('stage-to-chat'), page.getByTestId('stage-more')]
    // 演示账号首次打开会弹新手引导：出现时点「跳过」。
    await page.addLocatorHandler(page.locator('.tut-skip'), (skip) => skip.click())
    await pickMode(page, composer.or(toChat).or(more).first())
    if (!(await composer.isVisible()) && (await more.isVisible())) await more.click()
    if (await toChat.isVisible()) await toChat.click()
    await composer.waitFor()
    await page.waitForFunction(() => typeof window.__KITE_MOCK_PERMISSION__ === 'function')
    await page.waitForTimeout(1000)
    const scene = async (name) => { await page.evaluate((n) => window.__KITE_MOCK_PERMISSION__(n), name); await page.waitForTimeout(150) }
    const layout = async () => Object.fromEntries(await Promise.all(['chat-composer', 'chat-composer-input', 'chat-composer-attach', 'chat-stop', 'chat-scroll'].map(async (id) => [id, await rects(page, `[data-testid="${id}"]`)])))
    await scene('none')
    check(await chip.count() === 0, `${label}: 读不到档时仍显示权限`)
    const before = await layout()
    check(Object.values(before).every((r) => r.length === 1), `${label}: 没量到输入框与对话流 ${JSON.stringify(before)}`)
    const steady = async (what) => same(await layout(), before, `${label}: ${what}前后布局变了`)
    for (const name of ['default', 'start', 'custom', 'queued', 'applying', 'offline', 'shared', 'old', 'busy']) {
      await scene(name)
      await chip.waitFor()
      await steady(name)
      const [box, bar] = [(await rects(page, '.ccp-perm'))[0], (await rects(page, '.ccp-bar'))[0]]
      check(box.h === 28 && box.t >= bar.t && box.t + box.h <= bar.t + bar.h && !(await overflow(page, '.ccp-bar')), `${label}: ${name} 的盾牌超出输入框 ${JSON.stringify([box, bar])}`)
      if (['start', 'queued', 'offline', 'busy'].includes(name)) {
        await chip.click()
        await page.getByTestId('permission-pop').waitFor()
        await page.waitForTimeout(250)
        await steady(`${name} 的浮层`)
        const pop = (await rects(page, '[data-testid="permission-pop"]'))[0]
        check(pop.l >= 0 && pop.t >= 0 && pop.l + pop.w <= view.width && !(await overflow(page, '[data-testid="permission-pop"]')), `${label}: ${name} 的浮层超出屏幕 ${JSON.stringify(pop)}`)
        await shot(page, `${label}-pop-${name}`)
        if (name !== 'busy') await page.keyboard.press('Escape')
      } else await shot(page, `${label}-${name}`)
    }
    await page.getByTestId('permission-when-now').click()
    await page.locator('[data-testid="permission-option"][data-mode="bypassPermissions"]').click()
    await page.locator('.cd-lines li').nth(2).waitFor()
    await steady('确认框')
    await shot(page, `${label}-confirm`)
    await page.locator('.cd-cancel').click()
    for (const name of ['failed', 'applied']) {
      await scene('applying')
      await scene(name)
      await page.waitForTimeout(300)
      check(await page.locator('[data-testid^="toast"]').count() > 0, `${label}: ${name} 没有提示`)
      await steady(name)
      await shot(page, `${label}-${name}`)
    }
  })
  await run('permission-card', view, url({ permDemo: 'idle', dialog: 'waiting', inbox: 'decisions' }), async (page, label) => {
    await pickMode(page, page.getByTestId('waiting-deck-top'))
    await page.waitForFunction(() => typeof window.__KITE_MOCK_PUSH_DECISION__ === 'function' && typeof window.__KITE_MOCK_PERMISSION__ === 'function')
    const en = view.lang === 'en-US'
    await page.evaluate((x) => window.__KITE_MOCK_PUSH_DECISION__({ id: 'ps_gate', kind: 'permission_switch', status: 'pending', question: '', options: ['approve', 'decline'], sessionId: 's_lead', sessionTitle: '', asker: { kind: 'session', name: x.asker }, createdAt: new Date().toISOString(), context: JSON.stringify({ from: 'auto', mode: 'acceptEdits', when: 'after_turn', needs: [], reason: x.reason, snapshot: 'h1' }) }), en ? { asker: 'The host', reason: 'A dozen copy files to edit; confirming each one is slow' } : { asker: '主持', reason: '要连续改十几个文案文件，逐个确认太慢' })
    const card = page.locator('[data-testid="waiting-deck-top"] [data-kind="permission_switch"]')
    for (let i = 0; i < 14 && !(await card.count()); i++) { await page.getByTestId('waiting-deck-next').click(); await page.waitForTimeout(450) }
    await card.waitFor()
    check(!(await overflow(page, '.psc, .psc-lines')), `${label}: 申请卡横向溢出`)
    await shot(page, label)
  })
}
// 选中的字：全选含「@」的正文，字对选中底 ≥ 4.5、选中底对输入框底 ≥ 3。底色取屏幕上实际画出来的（浏览器会改动不透明的选中底色）。
const paintedBg = async (page, input) => {
  const box = await input.boundingBox()
  const png = await page.screenshot({ clip: { x: box.x + 6, y: box.y + 4, width: 100, height: 20 } })
  return page.evaluate(async (src) => {
    const img = new Image()
    img.src = src
    await img.decode()
    const ctx = Object.assign(document.createElement('canvas'), { width: img.width, height: img.height }).getContext('2d')
    ctx.drawImage(img, 0, 0)
    const { data } = ctx.getImageData(0, 0, img.width, img.height)
    const seen = {}
    for (let i = 0; i < data.length; i += 4) { const k = data.slice(i, i + 3).join(); seen[k] = (seen[k] ?? 0) + 1 }
    return Object.entries(seen).sort((a, b) => b[1] - a[1])[0][0].split(',').map(Number)
  }, `data:image/png;base64,${png.toString('base64')}`)
}
const contrast = (...colors) => {
  const [a, b] = colors.map((c) => c.map((v) => v / 255).map((v) => (v <= 0.04045 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4))).map(([r, g, b]) => 0.2126 * r + 0.7152 * g + 0.0722 * b)
  return +((Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05)).toFixed(2)
}
for (const theme of ['light', 'dark']) {
  for (const [where, url, inputId, mentionId] of [
    ['chat', '/actions?mock=1&task=task:t_login&session=s_lead', 'chat-composer-input', 'chat-composer-mention'],
    ['new', `/e2e/new-work.html?c=composer&initMachine=PC-A&initAgent=claude&lang=zh&theme=${theme}`, 'nwc-input', 'nwc-mention'],
  ]) await run(`selection-${where}`, { width: 1440, theme }, url, async (page, label) => {
    const input = page.getByTestId(inputId)
    if (where === 'chat') {
      await page.addLocatorHandler(page.locator('.tut-skip'), (skip) => skip.click())
      const [toChat, more] = [page.getByTestId('stage-to-chat'), page.getByTestId('stage-more')]
      await pickMode(page, input.or(toChat).or(more).first())
      if (!(await input.isVisible()) && (await more.isVisible())) await more.click()
      if (await toChat.isVisible()) await toChat.click()
    }
    await input.fill('先看一下 ')
    const style = () => input.evaluate((el) => { const s = getComputedStyle(el, '::selection'); return [s.color, s.backgroundColor] })
    const plain = await style()
    await input.press('End')
    await input.pressSequentially('@')
    await page.getByTestId('mention-opt').first().waitFor()
    await input.press('Enter')
    await page.getByTestId(mentionId).waitFor()
    await input.pressSequentially('上的草稿，再改两处文字')
    const [before, field] = [await rects(page, `[data-testid="${inputId}"]`), await paintedBg(page, input)]
    await input.press('Control+a')
    const [picked, bg] = [await style(), await paintedBg(page, input)]
    const [text, base] = [contrast(picked[0].match(/[\d.]+/g).slice(0, 3).map(Number), bg), contrast(bg, field)]
    console.log(`${label}: 字对选中底 ${text}，选中底对输入框底 ${base} ${JSON.stringify({ picked, bg, field })}`)
    check(text >= 4.5 && base >= 3, `${label}: 选中的字看不清（字对选中底 ${text}，选中底对输入框底 ${base}）`)
    same(picked, plain, `${label}: 有没有「@」时选中颜色不同`)
    same(await rects(page, `[data-testid="${inputId}"]`), before, `${label}: 选中前后输入框变了`)
    await shot(page, label)
  })
}
// 说明区放得下最多的内容：两位数让英文标题在 390 宽折成两行，下面 3 个自动（含一个已过期）都要完整可见。
await run('timezone-effect-full', { width: 390, lang: 'en-US' }, '/automations?mock=1&mockTz=UTC&mockTzMany=1', async (page, label) => {
  const add = page.getByTestId('bots-new')
  await pickMode(page, add)
  await add.click()
  await page.getByTestId('timezone-mismatch-change').click()
  const effect = page.getByTestId('timezone-effect')
  await effect.locator('li').nth(2).waitFor()
  await page.waitForTimeout(200)
  const got = await effect.evaluate((el) => {
    const range = document.createRange()
    range.selectNodeContents(el.querySelector('p'))
    const li = [...el.querySelectorAll('li')]
    return { title: el.querySelector('p').textContent, titleLines: new Set([...range.getClientRects()].map((r) => Math.round(r.top))).size, rows: li.length, first: li[0].textContent, bottom: el.getBoundingClientRect().bottom, lastBottom: li.at(-1).getBoundingClientRect().bottom }
  })
  check(got.title.includes('12 active automations') && got.titleLines === 2, `${label}: 标题没有折成两行，没测到最满的情形 ${JSON.stringify(got)}`)
  check(got.rows === 3 && got.first.includes('will not run'), `${label}: 不是 3 行含一条过期 ${JSON.stringify(got)}`)
  check(got.lastBottom <= got.bottom, `${label}: 第 3 个自动被裁掉 ${JSON.stringify(got)}`)
  console.log(`${label}: ${JSON.stringify(got)}`)
  await shot(page, label)
})
await auditNarrow()
await browser.close()
await writeFile(path.join(out, 'assertions.json'), `${JSON.stringify({ passed: failures.length === 0, failures }, null, 2)}\n`)
console.log(JSON.stringify({ passed: failures.length === 0, failures }, null, 2))
if (failures.length) process.exitCode = 1
