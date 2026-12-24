// Exercises the product routes. Fixtures stay in the browser test and never enter the application bundle.
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const base = process.env.BASE_URL || 'http://127.0.0.1:5761'
const out = path.resolve(process.env.GATE_OUT || 'terminal-dock-gate')
await mkdir(out, { recursive: true })
// 运维是应用：界面取 apps/ops/dist/index.html（先 pnpm build:apps），终端停靠区在宿主页里，「终端」按钮在应用里。
const opsHtml = await readFile(path.join(path.dirname(fileURLToPath(import.meta.url)), '../apps/ops/dist/index.html'), 'utf8').catch(() => '')
if (!opsHtml) { console.log('缺少 apps/ops/dist/index.html：先在 web/ 下运行 pnpm build:apps'); process.exit(1) }

const sizes = [[1440, 900], [700, 900], [390, 844]]
const themes = ['light', 'dark']
const languages = ['zh', 'en']
const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
const failures = []
let assertions = 0
const id = (name) => `[data-testid="${name}"]`
const now = () => new Date().toISOString()
const ready = { id: 'instance-ready', kind: 'server', name: 'Build server', state: 'running', actions: ['stop'],
  terminal: { state: 'ready', kind: 'ssh', serverId: 'geometry-server', address: '192.0.2.55', name: 'Build server', joinable: false } }
const stopped = { id: 'instance-off', kind: 'server', name: 'Offline server', state: 'stopped', actions: ['start'],
  terminal: { state: 'stopped', kind: 'ssh', serverId: 'geometry-off', address: '192.0.2.56', name: 'Offline server', joinable: false } }
const resources = { status: 'ok', total: 2, rows: [ready, stopped], fetchedAt: now() }
const catalog = { id: 'geometry', name: { zh: 'Cloud A', en: 'Cloud A' }, source: 'kite', authKind: 'token',
  fields: [], provides: ['resources'], tools: [], help: { zh: '', en: '' }, blurb: { zh: '', en: '' } }
const connection = { serviceId: 'svc_geometry', catalogId: catalog.id, name: 'Cloud A', account: 'test', scope: 'user',
  health: 'ok', writeMode: 'direct', resources }

const rects = (page, selector) => page.locator(selector).evaluateAll((elements) => elements.map((el) => {
  const r = el.getBoundingClientRect()
  return [r.x, r.y, r.width, r.height].map((v) => +v.toFixed(1))
}))
const boxHeights = (page) => page.locator([id('term-dock-head'), id('term-dock-tabs'), id('term-dock-body')].join(',')).evaluateAll(
  (elements) => elements.map((el) => el.offsetHeight),
)
const same = (a, b) => JSON.stringify(a) === JSON.stringify(b)
const localeText = {
  zh: { terminal: '终端', two: '2 条会话', running: '在跑', current: '进行中', history: '历史', stop: '服务器已关机' },
  en: { terminal: 'Terminal', two: '2 sessions', running: 'Running', current: 'In progress', history: 'History', stop: 'The server is stopped' },
}

async function verify(width, height, theme, lang) {
  const tag = `${width}-${theme}-${lang}`
  const check = (assertion, message) => {
    assertions++
    if (!assertion) failures.push(`${tag}: ${message}`)
  }
  const context = await browser.newContext({
    viewport: { width, height }, colorScheme: theme, locale: lang === 'en' ? 'en-US' : 'zh-CN', reducedMotion: 'reduce',
  })
  const page = await context.newPage()
  page.setDefaultTimeout(12_000)
  page.on('pageerror', (err) => failures.push(`${tag}: page error: ${err.message}`))
  await context.addInitScript(([theme, lang]) => {
    try {
      localStorage.setItem('kite.theme', theme)
      localStorage.setItem('kite.lang', lang)
    } catch { /* 沙箱里的应用框架没有存储 */ }
  }, [theme, lang])
  const json = (data) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(data) })
  const text = (data) => ({ status: 'done', result: { content: [{ type: 'text', text: JSON.stringify(data) }] } })
  const reply = (name) => ({
    kite_get_ops_overview: { connections: [connection], catalog: [catalog] }, kite_list_ops_resources: resources,
    kite_list_ops_calls: { calls: [] }, kite_list_plugins: { plugins: [] }, kite_list_plugin_cards: [],
  }[name] ?? {})
  await page.route('**/apps/*/views/*:open', (route) => route.fulfill(json({ url: '/v1/apps/views/ops', expiresAt: new Date(Date.now() + 60_000).toISOString(), sha256: '', version: '1.0.0' })))
  await page.route('**/apps/views/*', (route) => route.fulfill({ status: 200, contentType: 'text/html', body: opsHtml }))
  await page.route('**/apps/*/state/*', (route) => route.fulfill(json({ state: null, maxBytes: 65536 })))
  await page.route('**/apps/*/calls', (route) => route.fulfill(json(text(reply(route.request().postDataJSON().name)))))
  await page.route('**/auth/op-password/status', (route) => route.fulfill(json({ required: false, hasPin: false })))
  const copy = localeText[lang]
  try {
    await page.goto(`${base}/apps/ops?mock=1&apps=1`)
    const app = page.frameLocator(id('app-frame'))
    await app.locator(`${id('k-rail-item')}[data-key="svc_geometry"]`).click()
    const button = app.locator(id('ops-terminal'))
    await button.waitFor()
    await button.scrollIntoViewIfNeeded()
    const resourceRow = `${id('k-table-row')}:first-child`
    const before = await rects(app, resourceRow)
    check((await button.innerText()).trim() === copy.terminal, 'zero-session label')
    const buttonBefore = await rects(app, id('ops-terminal'))

    await button.click()
    await page.locator(`${id('term-dock')}[data-state="open"]`).waitFor()
    await page.locator(id('term-dock-add')).click()
    await page.waitForFunction(() => document.querySelectorAll('[data-testid="term-dock-tab"]').length === 2)
    await page.waitForFunction(() => document.querySelectorAll('[data-testid="term-dock"] .term-host').length === 2)
    const [head, tabs] = await boxHeights(page)
    check(head === 56 && tabs === 38, `dock header ${head}px, tabs ${tabs}px`)
    const pane = page.locator(`${id('term-dock-body')} .td-pane:visible .term-host`)
    await pane.evaluate((el) => { el.dataset.sameScreen = 'retained' })
    await page.screenshot({ path: path.join(out, `dock-${tag}.png`) })

    const firstActive = await pane.getAttribute('data-same-screen')
    check(firstActive === 'retained', 'screen did not mount before collapse')
    await page.locator(id('term-dock-hide')).click()
    // 会话数经宿主上下文送进应用，晚一拍到
    await button.filter({ hasText: copy.two }).waitFor({ timeout: 5000 }).catch(() => undefined)
    check((await button.innerText()).trim() === copy.two, 'two-session label')
    const buttonAfter = await rects(app, id('ops-terminal'))
    const after = await rects(app, resourceRow)
    check(same(buttonBefore, buttonAfter), `button geometry ${JSON.stringify(buttonBefore)} → ${JSON.stringify(buttonAfter)}`)
    check(same(before, after), `resource cells after collapse ${JSON.stringify(before)} → ${JSON.stringify(after)}`)
    await button.click()
    await page.locator(`${id('term-dock')}[data-state="open"]`).waitFor()
    check(await page.locator(id('term-dock-tab')).count() === 2, 'reopen creates a duplicate tab')
    check(await pane.getAttribute('data-same-screen') === 'retained', 'reopen replaces the terminal screen')

    const add = page.locator(id('term-dock-add'))
    for (let n = 3; n <= 6; n++) {
      await add.click()
      await page.waitForFunction((count) => document.querySelectorAll('[data-testid="term-dock-tab"]').length === count, n)
    }
    const dockBeforeTip = await boxHeights(page)
    await add.click()
    await page.locator(id('term-dock-limit')).waitFor()
    check(same(dockBeforeTip, await boxHeights(page)), 'limit tooltip shifts dock regions')
    check(await page.locator(id('term-dock-tab')).count() === 6, 'limit tooltip created a seventh tab')
    await page.keyboard.press('Escape')
    check(await page.locator(`${id('term-dock')}[data-state="open"]`).count() === 1, 'Escape collapsed terminal')
    await page.locator(id('term-dock-end-all')).click()
    const confirm = page.getByRole('alertdialog')
    await confirm.waitFor()
    check(await confirm.locator('li').count() === 0, 'end confirmation is not a single paragraph')
    await page.keyboard.press('Escape')
    await confirm.waitFor({ state: 'hidden' })
    check(await page.locator(`${id('term-dock')}[data-state="open"]`).count() === 1, 'Escape from confirmation collapsed terminal')
    await page.locator(id('term-dock-hide')).click()

    await page.evaluate(async () => {
      const app = document.querySelector('#app').__vue_app__
      await app.config.globalProperties.$router.push({ path: '/ops', query: { terminal: 'open', server: 'geometry-off' } })
    })
    const tip = app.locator(id('ops-terminal-tip'))
    await tip.waitFor()
    check((await tip.innerText()).includes(copy.stop), 'unavailable deep link copy')
    check(same(before, await rects(app, resourceRow)), 'link tooltip shifts resource cells')

    await page.evaluate(async () => {
      const app = document.querySelector('#app').__vue_app__
      const pinia = app.config.globalProperties.$pinia
      const { useFleetStore } = await import('/src/stores/fleet.ts')
      const fleet = useFleetStore(pinia)
      const now = Date.now()
      const time = (minutes) => new Date(now - minutes * 60_000).toISOString()
      const terminal = (index, minutes, ended = false) => ({
        id: `term-geometry-${index}`, machineId: '', serverId: ended ? 'geometry-history' : 'geometry-server',
        target: { kind: 'server', name: ended ? 'Archive server' : 'Build server', address: '192.0.2.55' },
        kind: 'ssh', agent: 'shell', vendor: 'shell', workspace: '', tui: true, running: !ended,
        startedAt: time(minutes), updatedAt: time(minutes), endedAt: ended ? time(1) : undefined,
        lastCommand: { text: ended ? 'pwd' : 'tail -f app.log', running: !ended, at: Date.parse(time(1)) },
        task: { id: `tk-geometry-${index}`, role: 'main', title: `term-geometry-${index}` },
      })
      fleet.sessions = [
        terminal(1, 4), terminal(2, 3), terminal(3, 7, true),
        ...Array.from({ length: 20 }, (_, index) => ({
          id: `chat-geometry-${index}`, machineId: fleet.machines[0]?.id ?? 'geometry-device', kind: 'agent',
          agent: 'codex', vendor: 'codex', running: true, workspace: '/workspace', startedAt: time(20 + index), updatedAt: time(20 + index),
          task: { id: `tk-chat-${index}`, role: 'main', codename: `Action ${index + 1}` },
        })),
      ]
      await app.config.globalProperties.$router.push('/actions')
    })
    await page.locator(id('ac-term-card')).first().waitFor()
    const sidebar = page.locator('.ac-list-scroll')
    const sidebarText = await sidebar.innerText()
    check(sidebarText.includes(copy.running), 'localized running command marker missing')
    check(!/term-geometry-|192\.0\.2\.|\bterminal\.[a-z]|lastCommand|sessionId/.test(sidebarText), 'sidebar leaks a session identifier, address, or copy key')
    const groups = await sidebar.evaluate((el) => {
      let group = ''
      const cards = {}
      for (const child of el.children) {
        if (child.matches('.ac-group')) group = child.textContent.trim()
        if (child.matches('[data-testid="ac-term-card"]')) cards[child.querySelector('.ts-name b').textContent.trim()] = group
        if (child.querySelector('.ac-item-name b')?.textContent.trim() === 'Action 1') cards['Action 1'] = group
      }
      const nested = [...el.querySelectorAll('*')].filter((child) => {
        const css = getComputedStyle(child)
        return (/(auto|scroll)/.test(css.overflowY) && child.scrollHeight > child.clientHeight + 1)
          || (/(auto|scroll)/.test(css.overflowX) && child.scrollWidth > child.clientWidth + 1)
      })
      return { cards, nested: nested.map((el) => el.className), overflow: el.scrollWidth > el.clientWidth || el.scrollHeight > el.clientHeight }
    })
    check(groups.cards['Build server'] === copy.current && groups.cards['Action 1'] === copy.current, 'terminal and action are not mixed in the current group')
    check(groups.cards['Archive server'] === copy.history, 'ended terminal is not in history')
    if (width <= 760) {
      const card = await page.locator(id('ac-term-card')).first().evaluate((el) => el.offsetWidth)
      const action = await page.locator('.ac-task-row').first().evaluate((el) => el.offsetWidth)
      check(card === 216 && action === 216, `narrow cards: terminal ${card}px, action ${action}px`)
    }
    check(groups.overflow && groups.nested.length === 0, `sidebar scroll container or nested scroll is incorrect: ${groups.nested.join(', ')}`)
    await page.screenshot({ path: path.join(out, `actions-${tag}.png`) })
    if (width > 760) {
      // 侧栏横向溢出门：选中的行动在侧栏里展开主对话行（交接按钮悬停才出现或常显，再加草稿标），各档侧栏宽度下都不许横向撑出，悬停前后各行位置与高度不变。
      await page.goto(`${base}/actions?mock=1&wfmock=1`)
      await page.locator('[data-testid="ac-task-task:t_login"] .ac-item').click()
      const main = page.locator(id('task-main')).first()
      await main.waitFor()
      await main.evaluate((row, word) => {
        for (const cls of ['tt-draft']) {
          const el = document.createElement('span')
          el.className = cls
          el.textContent = word
          for (const attr of row.attributes) if (attr.name.startsWith('data-v-')) el.setAttribute(attr.name, '')
          row.querySelector('.tt-handoff').before(el)
        }
      }, lang === 'en' ? 'Draft' : '草稿')
      const overflow = () => page.locator('.ac-list-scroll').evaluate((el) => el.scrollWidth - el.clientWidth)
      for (const w of [190, 200, 222, 260, 320]) {
        await page.addStyleTag({ content: `.ac-grid{grid-template-columns:${w}px minmax(0,1fr)!important}` })
        const rows = '.ac-list-scroll .ac-item-row, .ac-list-scroll .tt-row'
        await main.locator('.tt-handoff').evaluate((el) => el.classList.remove('prominent'))
        await page.mouse.move(2, 2)
        const still = await rects(page, rows)
        for (const prominent of [false, true]) {
          await main.locator('.tt-handoff').evaluate((el, on) => el.classList.toggle('prominent', on), prominent)
          await main.hover()
          check(await overflow() <= 0, `sidebar ${w}px hover main row (prominent=${prominent}): horizontal overflow ${await overflow()}px`)
          if (!prominent) check(same(still, await rects(page, rows)), `sidebar ${w}px hovering the main row shifts rows`)
        }
        await page.locator('.ac-list-scroll .ac-item').nth(1).hover()
        check(await overflow() <= 0, `sidebar ${w}px hover card: horizontal overflow ${await overflow()}px`)
      }
    }
  } catch (err) {
    failures.push(`${tag}: ${err.message.split('\n')[0]}`)
    await page.screenshot({ path: path.join(out, `error-${tag}.png`) }).catch(() => {})
  } finally {
    await context.close()
  }
}

try {
  for (const [width, height] of sizes) for (const theme of themes) for (const lang of languages) {
    await verify(width, height, theme, lang)
  }
} finally {
  await browser.close()
}
await writeFile(path.join(out, 'result.json'), JSON.stringify({ assertions, failures }, null, 2))
console.log(`Terminal dock geometry: ${assertions} assertions, ${failures.length} failures`)
for (const fail of failures) console.error(fail)
if (failures.length) process.exitCode = 1
