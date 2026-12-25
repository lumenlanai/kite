// 已结束行动「对话」页的几何门：成员浮层打开 / 收起前后，胶囊行与对话区的位置、尺寸一个像素都不变（提示一律不占位）。
// 另含 F-MCP-J10：成员页头的工具胶囊与「没生效」浮层出现前后，页头、元信息行、对话流与输入框不动（?mockTools=…）。
// 另含等待图标：同一页里依次收到五种等待清单，成员行与页头的高度、名字起点不变，角标不越过名字、圆底与行底同色（普通 / 悬停 / 选中，深浅色，1440 与 390 宽）。
// 页面是 dev server 的 mock 数据：演示行动 t_hw 有 17 个对话（主持 1 + 成员 16，含已收起的），多于 8 个，走成员浮层。
// 用法：pnpm dev --host 127.0.0.1 --port 5763 --strictPort & ，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5763 GATE_OUT=<目录> node e2e/history-record-geometry.mjs
// 有断言失败时退出码为 1，失败清单与截图都在 GATE_OUT。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const base = (process.env.BASE_URL || 'http://127.0.0.1:5763').replace(/\/+$/, '')
const out = path.resolve(process.env.GATE_OUT || 'history-record-gate')
await mkdir(out, { recursive: true })
const failures = []
let checks = 0
let stage = '启动'
const check = (ok, msg) => (checks++, ok || failures.push(msg))
const at = (s) => { stage = s; console.log(`· ${s}`) }
const finish = async (timeout) => {
  failures.slice(0, 40).forEach((f) => console.log(`  ✗ ${f}`))
  console.log(`共 ${checks} 条断言，${failures.length} 条失败${timeout ? `；超时，停在「${stage}」` : ''}`)
  await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures, timeout: timeout ? stage : undefined }, null, 2)).catch(() => undefined)
  process.exit(failures.length || timeout ? 1 : 0)
}
setTimeout(() => void finish(true), 5 * 60_000)

const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
const page = await browser.newPage({ viewport: { width: 1366, height: 860 }, locale: 'zh-CN' })
const settle = () => page.evaluate(async () => {
  await document.fonts.ready
  const finite = document.getAnimations().filter((a) => a.effect && a.effect.getComputedTiming().iterations !== Infinity)
  await Promise.race([Promise.all(finite.map((a) => a.finished.catch(() => undefined))), new Promise((r) => setTimeout(r, 3000))])
  await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))
})
// 胶囊行、对话区、整页的几何（含页面滚动位置）。
const layout = () => page.evaluate(() => {
  const box = (sel) => { const e = document.querySelector(sel); if (!e) return null; const r = e.getBoundingClientRect(); return { l: r.left + scrollX, t: r.top + scrollY, w: r.width, h: r.height } }
  return { chips: box('[data-testid="history-record-chips"]'), pane: box('.hrv-pane'), root: box('[data-testid="history-record"]'), scroll: [scrollX, scrollY], chipCount: document.querySelector('[data-testid="history-record-chips"]')?.children.length ?? -1 }
})
const same = (a, b) => !!a && !!b && ['l', 't', 'w', 'h'].every((k) => Math.abs(a[k] - b[k]) <= 0.5)
const sameLayout = (a, b, what) => {
  check(same(a.chips, b.chips), `${what}：胶囊行位置或尺寸变了 ${JSON.stringify(a.chips)} → ${JSON.stringify(b.chips)}`)
  check(same(a.pane, b.pane), `${what}：对话区位置或尺寸变了 ${JSON.stringify(a.pane)} → ${JSON.stringify(b.pane)}`)
  check(same(a.root, b.root), `${what}：对话页整体尺寸变了`)
  check(a.scroll.join() === b.scroll.join(), `${what}：页面滚动位置变了`)
  check(a.chipCount === b.chipCount, `${what}：胶囊行子节点数变了 ${a.chipCount} → ${b.chipCount}`)
}
const picker = '[data-testid="history-talk-picker"]'
const openPicker = async () => {
  await page.click('[data-testid="history-record-talks"]')
  await page.waitForSelector(picker, { state: 'visible', timeout: 10_000 })
  await settle()
}
const closePicker = async () => {
  await page.keyboard.press('Escape')
  await page.waitForSelector(picker, { state: 'detached', timeout: 10_000 })
  await settle()
}

try {
  at('打开已结束行动的对话页')
  await page.goto(`${base}/actions?mock=1&task=task:t_hw`, { waitUntil: 'load' })
  await page.waitForSelector('[data-testid="history-record-talks"]', { timeout: 60_000 })
  await settle()
  const closed = await layout()
  check(!!closed.chips && !!closed.pane, '对话页没有胶囊行或对话区')
  check((await page.textContent('[data-testid="history-record-talks"]'))?.includes('成员 · 16'), '按钮应写「成员 · 16」')
  await page.screenshot({ path: path.join(out, 'closed.png') })

  at('打开成员浮层')
  await openPicker()
  const info = await page.evaluate((sel) => {
    const p = document.querySelector(sel)
    const b = document.querySelector('[data-testid="history-record-talks"]').getBoundingClientRect()
    const r = p.getBoundingClientRect()
    return { inBody: p.parentElement === document.body, fixed: getComputedStyle(p).position === 'fixed', belowBtn: r.top >= b.bottom - 1, items: p.querySelectorAll('[data-testid="history-talk-item"]').length }
  }, picker)
  check(info.inBody, '浮层应挂在 body 下，不进胶囊行与对话区之间')
  check(info.fixed, '浮层应是浮动定位')
  check(info.belowBtn, '浮层应贴在按钮下方')
  check(info.items > 0 && info.items <= 40, `浮层首批应渲染 1–40 条，实际 ${info.items}`)
  sameLayout(closed, await layout(), '浮层打开后')
  await page.screenshot({ path: path.join(out, 'open.png') })

  at('筛选无结果')
  await page.fill('[data-testid="history-talk-filter"]', '不存在的名称')
  await settle()
  check(await page.isVisible('[data-testid="history-talk-nomatch"]'), '筛选无结果时应出现「没有匹配的对话。」')
  sameLayout(closed, await layout(), '筛选无结果时')

  at('收起浮层')
  await closePicker()
  sameLayout(closed, await layout(), '浮层收起后')

  at('完整输出读取失败时的布局')
  await page.waitForSelector('[data-testid="chat-rows"] [data-row-key]', { timeout: 10_000 })
  const blobId = 'a'.repeat(64)
  const sessionId = await page.evaluate(async (id) => {
    const { useConvStore } = await import('/src/stores/conv.ts')
    const conv = useConvStore()
    const key = Object.keys(conv.entries).find((k) => k.startsWith('rec:') && conv.entries[k].watchers && conv.entries[k].record)
    if (!key) throw new Error('未找到当前记录')
    const sessionId = key.slice(4)
    const e = conv.entries[key]
    const seq = e.lastSeq + 1
    // 记录视图只收自己请求的回包（按编号投递），门这里直接把一条带完整输出的 shell 条目放进记录条目（整条换新才会重算）。
    conv.entries[key] = {
      ...e, rev: e.rev + 1, lastSeq: seq, items: [...e.items, {
        id: 'geometry-shell', kind: 'user', seq, text: '! echo geometry',
        shell: { command: 'echo geometry', state: 'done', stdout: 'geometry', ref: { id, bytes: 8192 } },
      }],
    }
    return sessionId
  }, blobId)
  const bodyPath = `/sessions/${encodeURIComponent(sessionId)}/conv-blobs/${blobId}`
  let releaseFailure
  let laterPages = 0
  const failure = new Promise((resolve) => { releaseFailure = resolve })
  // 首页取到、后面的页一直 503：提示只弹一次，按退避重取，不对同一偏移连发。
  await page.route((url) => url.pathname.endsWith(bodyPath), async (route) => {
    if (new URL(route.request().url()).searchParams.get('offset') === '0') {
      await route.fulfill({ status: 200, json: { content: 'geometry\n', nextOffset: 9 } })
      return
    }
    laterPages++
    await failure
    await route.fulfill({ status: 503, json: { error: 'retry' } })
  })
  const sent = page.waitForRequest((r) => r.method() === 'GET' && new URL(r.url()).pathname.endsWith(bodyPath) && new URL(r.url()).searchParams.get('offset') !== '0', { timeout: 10_000 })
  await page.getByTestId('chat-shell-body').click()
  check(!!(await sent), '完整输出读取请求应已经发出')
  const selector = '[data-testid="chat-rows"] [data-row-key], [data-testid="chat-shell"]'
  const before = await page.evaluate((sel) => {
    window.geometryNodes = Array.from(document.querySelectorAll(sel))
    const boxes = window.geometryNodes.map((node) => {
      const { left: l, top: t, width: w, height: h } = node.getBoundingClientRect()
      return { l, t, w, h }
    })
    return { boxes, rows: window.geometryNodes.some((node) => node.hasAttribute('data-row-key')),
      cards: window.geometryNodes.some((node) => node.matches('[data-testid="chat-shell"]')) }
  }, selector)
  check(before.rows && before.cards, '测量前应有可见行与输出卡片')
  releaseFailure()
  const toast = page.getByTestId('toast').filter({ hasText: '没能取到完整输出' })
  await toast.waitFor({ state: 'visible', timeout: 10_000 })
  check(await toast.isVisible(), '失败提示应出现在顶部浮层')
  const after = await page.evaluate((sel) => {
    const nodes = Array.from(document.querySelectorAll(sel))
    return { sameNodes: nodes.length === window.geometryNodes.length && nodes.every((node, i) => node === window.geometryNodes[i]),
      boxes: nodes.map((node) => {
        const { left: l, top: t, width: w, height: h } = node.getBoundingClientRect()
        return { l, t, w, h }
      }) }
  }, selector)
  check(after.sameNodes && after.boxes.length > 0, '提示前后应测到同一批行和卡片节点')
  before.boxes.forEach((box, i) => check(same(box, after.boxes[i]), `读取失败改变了第 ${i + 1} 个节点的布局`))
  await page.waitForTimeout(3500)
  check(laterPages <= 3, `后面的页持续 503 时 3.5 秒内请求了 ${laterPages} 次，应按退避不超过 3 次`)

  // F-MCP-J10：成员页头的「云鸢工具没有接上」胶囊、「没生效」浮层出现前后（宽 1440 / 窄 820），
  // 页头高度、元信息行高度、对话流首条与输入框的位置都不变；元信息行始终是一行。
  // 在对话模式下量：「查看」只在对话页的浮层上（终端页没有模型小卡，不带按钮）。
  for (const width of [1440, 820]) {
    for (const scene of ['detached', 'one', 'two']) {
      at(`成员会话 ${scene} @${width}`)
      const tab = await browser.newPage({ viewport: { width, height: 860 }, locale: 'zh-CN' })
      await tab.goto(`${base}/actions?mock=1&mockUiMode=easy&mockTools=${scene}&task=task:t_login&session=s_tools`, { waitUntil: 'load' })
      await tab.waitForSelector('[data-testid="companion-head-meta"]', { timeout: 60_000 })
      // 量之前等对话流首条已出现、且页头、元信息行、首条与输入框连续两帧不动：页头与胶囊比对话流早约 200 毫秒出现，
      // 早量会把还没渲染的首条记成「没有」。不用固定等待。
      const measureHead = () => tab.evaluate(() => new Promise((resolve) => {
        const box = (sel) => { const e = document.querySelector(sel); if (!e) return null; const r = e.getBoundingClientRect(); return { l: r.left, t: r.top, w: r.width, h: r.height } }
        const meta = '[data-testid="companion-head-meta"]'
        const toolsBox = () => {
          const e = document.querySelector('[data-testid="companion-head-tools-detached"]')
          return e ? { last: e.closest(`${meta} > *`) === document.querySelector(meta)?.lastElementChild, l: e.getBoundingClientRect().left } : null
        }
        const read = () => ({ head: box('[data-testid="companion-head"]'), meta: box(meta),
          row: box('[data-testid="chat-rows"] [data-row-key]'), composer: box('[data-testid="chat-composer"]'),
          // 元信息行里的常驻项（电脑、智能体、模型、目录……），以及工具没接上的胶囊是不是这一行最后一个、在它们右边。
          chips: [...document.querySelectorAll(`${meta} > .ch-mi`)].map((e) => { const r = e.getBoundingClientRect(); return [e.textContent.trim(), Math.round(r.left * 2) / 2, Math.round(r.top * 2) / 2, Math.round(r.width * 2) / 2] }),
          tools: toolsBox() })
        const t0 = performance.now()
        let last = ''
        const step = () => {
          const now = read()
          const sig = JSON.stringify(now)
          const ready = !!now.row && sig === last
          if (ready || performance.now() - t0 > 5000) return resolve({ ...now, settled: ready })
          last = sig
          requestAnimationFrame(step)
        }
        requestAnimationFrame(step)
      }))
      const chip = '[data-testid="companion-head-tools-detached"]'
      const toast = tab.getByTestId('toast').filter({ hasText: '没生效' })
      if (scene === 'detached') await tab.waitForSelector(chip, { timeout: 10_000 })
      else await toast.first().waitFor({ state: 'visible', timeout: 10_000 })
      const shown = await measureHead()
      if (scene === 'two') check((await toast.first().getByTestId('toast-action').textContent()) === '查看', `@${width}：两项浮层应带「查看」`)
      if (scene === 'two') {
        // 带按钮的提示排成一行：短文案时正文只有一行高，按钮与正文垂直居中对齐。
        const row = await toast.first().evaluate((e) => {
          const msg = e.querySelector('.toast-msg').getBoundingClientRect(), btn = e.querySelector('[data-testid="toast-action"]').getBoundingClientRect()
          return { dy: Math.abs((msg.top + msg.height / 2) - (btn.top + btn.height / 2)), msgH: msg.height, lineH: parseFloat(getComputedStyle(e.querySelector('.toast-msg')).lineHeight) }
        })
        check(row.dy <= 2 && row.msgH < row.lineH * 1.5, `two@${width}：带「查看」的浮层应是一行、按钮与正文垂直居中 ${JSON.stringify(row)}`)
      }
      if (scene === 'one') check(await toast.first().getByTestId('toast-action').count() === 0, `@${width}：单项浮层不带按钮`)
      if (scene !== 'detached') {
        // 浮层贴在页面顶部（顶栏之上），按提醒级显示；它不在文档流里，下面「前后不变」的断言照常量页头与对话流。
        const box = await toast.first().evaluate((e) => ({ t: e.getBoundingClientRect().top, warn: e.classList.contains('warn'), position: getComputedStyle(e.closest('.toast-host')).position }))
        check(box.t <= 16 && box.warn && box.position === 'fixed', `${scene}@${width}：没生效浮层应贴在页面顶部、按提醒级显示 ${JSON.stringify(box)}`)
      }
      if (scene === 'detached') await tab.waitForSelector(chip, { state: 'detached', timeout: 10_000 })
      else await toast.first().waitFor({ state: 'detached', timeout: 15_000 })
      const gone = await measureHead()
      check(shown.settled && gone.settled, `${scene}@${width}：5 秒内页头或对话流一直在动，没法量 ${JSON.stringify([shown, gone])}`)
      check(!!shown.head && !!shown.meta, `${scene}@${width}：没测到页头`)
      check(shown.meta && shown.meta.h <= 18.5, `${scene}@${width}：元信息行换成了多行（高 ${shown.meta?.h}）`)
      check(shown.head?.h === gone.head?.h && shown.meta?.h === gone.meta?.h, `${scene}@${width}：页头或元信息行高度变了 ${JSON.stringify([shown.head, shown.meta])} → ${JSON.stringify([gone.head, gone.meta])}`)
      // 胶囊出现与消失前后，这一行的高度与纵坐标不变。
      check(Math.abs((shown.meta?.t ?? -1) - (gone.meta?.t ?? -2)) <= 0.5 && Math.abs((shown.meta?.h ?? -1) - (gone.meta?.h ?? -2)) <= 0.5, `${scene}@${width}：元信息行的纵坐标或高度变了 ${JSON.stringify(shown.meta)} → ${JSON.stringify(gone.meta)}`)
      if (scene === 'detached') {
        // 工具没接上的胶囊排在元信息行最后，只用剩下的空间：它出现与消失前后，常驻项的横纵坐标与宽度都不变。
        check(!!shown.tools && shown.tools.last && shown.chips.every((c) => shown.tools.l >= c[1] + c[3]), `detached@${width}：工具没接上的胶囊应在元信息行最后 ${JSON.stringify([shown.tools, shown.chips])}`)
        check(!gone.tools && JSON.stringify(shown.chips) === JSON.stringify(gone.chips), `detached@${width}：胶囊出现前后常驻项的位置或宽度变了 ${JSON.stringify(shown.chips)} → ${JSON.stringify(gone.chips)}`)
      }
      for (const k of ['row', 'composer']) {
        if (shown[k] || gone[k]) check(Math.abs((shown[k]?.t ?? -1) - (gone[k]?.t ?? -2)) <= 0.5, `${scene}@${width}：${k} 的位置变了 ${JSON.stringify(shown[k])} → ${JSON.stringify(gone[k])}`)
      }
      await tab.screenshot({ path: path.join(out, `tools-${scene}-${width}.png`) })
      await tab.close()
    }
  }
  // 托管观察：成员行行尾不写在等什么；页头「等待中 n」胶囊、点开的浮层、停止 / 取消的结果提示出现和消失前后，
  // 行高、页头高度、元信息行、对话流首条与输入框的位置都不变（提示一律不占位）。many 有 7 项，浮层每页 5 行。
  const watchScenes = { watching: '等待中 1', paused: '等待中 1', handoff: null, timer: '等待中 1', many: '等待中 7' }
  for (const width of [1440, 820]) {
    for (const [scene, headChip] of Object.entries(watchScenes)) {
      at(`托管观察 ${scene} @${width}`)
      const tab = await browser.newPage({ viewport: { width, height: 860 }, locale: 'zh-CN' })
      const answers = [200, 503]
      await tab.route((url) => /\/(watches|timers)\/[^/]+\/cancel$/.test(new URL(url).pathname), (route) => { const code = answers.shift() ?? 200; return route.fulfill({ status: code, json: code === 200 ? {} : { error: 'request_unavailable' } }) })
      await tab.goto(`${base}/actions?mock=1&mockUiMode=easy&mockWatch=${scene}&task=task:t_login&session=s_tools`, { waitUntil: 'load' })
      await tab.waitForSelector('[data-testid="chat-rows"] [data-row-key]', { timeout: 60_000 })
      await tab.waitForSelector('[data-testid="companion-head-meta"]', { timeout: 15_000 })
      const frame = () => tab.evaluate(async () => {
        await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))
        const box = (sel) => { const e = document.querySelector(sel); if (!e) return null; const r = e.getBoundingClientRect(); return { t: r.top, h: r.height } }
        return ['[data-testid="companion-head"]', '[data-testid="companion-head-meta"]', '[data-session-row="s_tools"]', '[data-testid="chat-rows"] [data-row-key]', '[data-testid="chat-composer"]'].map(box)
      })
      const chipText = (sel) => tab.evaluate((q) => document.querySelector(q)?.textContent?.trim() ?? null, sel)
      const rc = await chipText('[data-session-row="s_tools"] .tt-chip')
      check(rc === null, `${scene}@${width}：成员行行尾应是空的，实际「${rc}」`)
      const hc = await chipText('[data-testid="watch-holds-chip"]')
      check(hc === headChip, `${scene}@${width}：页头胶囊应是「${headChip}」，实际「${hc}」`)
      const same2 = (x, y, what) => check(JSON.stringify(x) === JSON.stringify(y), `${scene}@${width}：${what}前后位置或高度变了 ${JSON.stringify(x)} → ${JSON.stringify(y)}`)
      const [head0, meta0] = await frame()
      check(!!head0 && meta0 && meta0.h <= 18.5, `${scene}@${width}：页头或元信息行没量到，或元信息行换成了多行`)
      if (!headChip) { await tab.close(); continue }
      const before = await frame()
      await tab.click('[data-testid="watch-holds-chip"]')
      await tab.waitForSelector('[data-testid="watch-holds-pop"]', { timeout: 10_000 })
      const pop = await tab.evaluate(() => { const p = document.querySelector('[data-testid="watch-holds-pop"]'); return { fixed: getComputedStyle(p).position === 'fixed', inBody: p.closest('[data-testid="companion-head"]') === null, rows: p.querySelectorAll('[data-testid="watch-holds-row"]').length, pager: p.querySelector('[data-testid="watch-holds-pager"]')?.textContent?.replace(/\s+/g, '') ?? '' } })
      check(pop.fixed && pop.inBody, `${scene}@${width}：浮层应是浮动定位、不在页头里`)
      check(scene === 'many' ? pop.rows === 5 && pop.pager.includes('1/2') : pop.rows === 1 && !pop.pager, `${scene}@${width}：浮层行数或翻页不对 ${JSON.stringify(pop)}`)
      same2(before, await frame(), '浮层打开')
      const toast = tab.getByTestId('toast')
      for (const text of ['已停止观察|已取消定时', '没能停止，请稍后再试']) {
        await tab.click('[data-testid="watch-holds-stop"]')
        await toast.filter({ hasText: new RegExp(text) }).first().waitFor({ state: 'visible', timeout: 10_000 })
        check((await toast.first().evaluate((e) => getComputedStyle(e.closest('.toast-host')).position)) === 'fixed', `${scene}@${width}：结果提示应是浮层`)
        same2(before, await frame(), `「${text}」提示出现`)
        await toast.first().waitFor({ state: 'detached', timeout: 15_000 })
        same2(before, await frame(), `「${text}」提示消失`)
      }
      await tab.screenshot({ path: path.join(out, `watch-${scene}-${width}.png`) })
      await tab.close()
    }
  }
  // 等待图标：同一页里由网页连接的帧入口依次收到「休息 → 等观察 → 停住 → 结果已到 → 明天的定时 → 只剩后台在跑」，
  // 侧栏成员行与页头的高度、名字起点与宽度都不变；角标不越过名字起点、不出行底，圆底与行底同色；减少动态效果时行里没有动画。
  const day = 86_400_000
  const held = { id: 'w_gate', label: '构建', state: 'running', deadlineAt: Date.now() + 1_800_000 }
  const holdStates = {
    rest: {}, watching: { watches: [held] }, paused: { watches: [{ ...held, state: 'paused', paused: true }] },
    handoff: { pendingWakes: 1 }, timer: { timers: [{ id: 'tm_gate', note: '回来看看', nextAt: Date.now() + day, maxWakes: 3, fired: 1 }] },
    background: { backgroundShells: 2 },
  }
  for (const [width, theme] of [[1440, 'light'], [1440, 'dark'], [390, 'light'], [390, 'dark']]) {
    const tab = await browser.newPage({ viewport: { width, height: 860 }, locale: 'zh-CN', colorScheme: theme, deviceScaleFactor: 2 })
    tab.setDefaultTimeout(30_000)
    at(`等待图标 @${width} ${theme}`)
    await tab.goto(`${base}/actions?mock=1&mockUiMode=easy&mockWatch=watching&task=task:t_login&session=s_tools`, { waitUntil: 'load' })
    const toggle = tab.getByTestId('ac-conversation-list-toggle')
    const row = tab.locator('[data-session-row="s_tools"]')
    const openList = async () => {
      if (width < 760 && (await toggle.getAttribute('aria-expanded')) !== 'true') await toggle.click()
      await row.scrollIntoViewIfNeeded()
      await tab.waitForTimeout(250)
    }
    await tab.waitForSelector('[data-testid="companion-head-meta"]')
    await openList()
    // 对话结尾行按阶段帧判断这一轮答完没有，演示数据只给了会话快照：补一帧。
    await tab.evaluate(async () => {
      const { kite } = await import('/src/api/ws.ts')
      kite.dispatch(JSON.stringify({ type: 'session.phase', payload: { sessionId: 's_tools', runId: 'run_gate', phase: 'ready', waiting: false, at: Date.now() } }))
    })
    let rev = 1
    for (const kind of ['selected', 'plain', 'hover']) {
      if (kind === 'plain') { await tab.locator('[data-session-row="s_lead"]').click(); await openList(); await tab.mouse.move(width - 5, 855) }
      if (kind === 'hover') await row.hover()
      let first = null
      for (const [state, extra] of Object.entries(holdStates)) {
        const got = await tab.evaluate(async ({ backgroundShells = 0, ...payload }) => {
          const { kite } = await import('/src/api/ws.ts')
          kite.dispatch(JSON.stringify({ type: 'session.phase', payload: { sessionId: 's_tools', runId: 'run_gate', phase: 'ready', waiting: false, backgroundShells, at: Date.now() + payload.rev } }))
          kite.dispatch(JSON.stringify({ type: 'session.watchlist', payload }))
          await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))
          const el = document.querySelector('[data-session-row="s_tools"]')
          const r = el.getBoundingClientRect()
          const rel = (e) => { const b = e.getBoundingClientRect(); return { l: +(b.left - r.left).toFixed(2), t: +(b.top - r.top).toFixed(2), h: +b.height.toFixed(2) } }
          const badge = el.querySelector('.al')
          let under = el
          while (under && /^(transparent|rgba\(0, 0, 0, 0\))$/.test(getComputedStyle(under).backgroundColor)) under = under.parentElement
          const head = document.querySelector('[data-testid="companion-head"]')
          const headName = document.querySelector('[data-testid="companion-head-title"]')
          const next = el.querySelector('[data-testid="agent-mark"]').nextElementSibling
          const tail = [...document.querySelectorAll('[data-testid="chat-turn-end"]')].at(-1)
          return {
            still: { row: +r.height.toFixed(2), next: rel(next).l, name: { l: rel(el.querySelector('.tt-row-name')).l, t: rel(el.querySelector('.tt-row-name')).t, h: rel(el.querySelector('.tt-row-name')).h, w: +el.querySelector('.tt-row-name').getBoundingClientRect().width.toFixed(2) }, head: head.getBoundingClientRect().height, headName: headName.getBoundingClientRect().left },
            tail: tail && { mark: tail.querySelector('[data-testid="hold-mark"]')?.dataset.hold ?? 'rest', h: tail.getBoundingClientRect().height, text: tail.textContent.trim() },
            headMark: head.querySelector('[data-testid="hold-mark"]')?.dataset.hold ?? 'rest',
            mark: el.querySelector('[data-testid="hold-mark"]')?.dataset.hold ?? '', selected: el.classList.contains('sel'), hovered: el.matches(':hover'),
            badge: badge && { right: badge.getBoundingClientRect().right - r.left, bottom: badge.getBoundingClientRect().bottom - r.top, bg: getComputedStyle(badge).backgroundColor, under: getComputedStyle(under).backgroundColor },
          }
        }, { sessionId: 's_tools', rev: ++rev, watches: [], timers: [], pendingWakes: 0, ...extra })
        const where = `等待图标 ${state} ${kind} @${width} ${theme}`
        check(got.mark === state, `${where}：图标是「${got.mark}」`)
        check(got.selected === (kind === 'selected') && (kind !== 'hover' || got.hovered), `${where}：没测到要测的那种行 ${JSON.stringify(got)}`)
        if (kind === 'selected') {
          check(got.headMark === state && got.tail?.mark === state, `${where}：页头或对话结尾行的图标不对 ${JSON.stringify(got)}`)
          // 窄屏上结尾那句话本来就会折行，只在桌面宽度上量它的高度。
          if (width >= 1000) got.still.tail = got.tail?.h
        }
        first ??= got.still
        check(JSON.stringify(got.still) === JSON.stringify(first), `${where}：行高、名字或页头变了 ${JSON.stringify(first)} → ${JSON.stringify(got.still)}`)
        if (got.badge) check(got.badge.right <= got.still.next && got.badge.bottom <= got.still.row + 0.05 && got.badge.bg === got.badge.under, `${where}：角标越过名字或行底，或圆底与行底不同色 ${JSON.stringify(got)}`)
        if (state === 'handoff') await tab.waitForTimeout(500) // 弹完再截
        await tab.screenshot({ path: path.join(out, `hold-${state}-${kind}-${width}-${theme}.png`) })
      }
    }
    await tab.emulateMedia({ reducedMotion: 'reduce', colorScheme: theme })
    for (const state of ['rest', 'watching', 'timer', 'background']) {
      const moving = await tab.evaluate(async ({ backgroundShells = 0, ...payload }) => {
        const { kite } = await import('/src/api/ws.ts')
        kite.dispatch(JSON.stringify({ type: 'session.phase', payload: { sessionId: 's_tools', runId: 'run_gate', phase: 'ready', waiting: false, backgroundShells, at: Date.now() + payload.rev } }))
        kite.dispatch(JSON.stringify({ type: 'session.watchlist', payload }))
        await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))
        const el = document.querySelector('[data-session-row="s_tools"]')
        return { mark: el.querySelector('[data-testid="hold-mark"]')?.dataset.hold, n: el.getAnimations({ subtree: true }).length }
      }, { sessionId: 's_tools', rev: ++rev, watches: [], timers: [], pendingWakes: 0, ...holdStates[state] })
      check(moving.mark === state && moving.n === 0, `等待图标 @${width} ${theme}：减少动态效果时 ${state} 行里还有动画 ${JSON.stringify(moving)}`)
    }
    await tab.close()
  }
  // 先有定时再打开页面，两个时区各开一页（此刻固定为 12 月 23 日 12:00 UTC）：第一次画出来就是小闹钟，不先闪过月亮；
  // 随后收到同一个绝对时刻（12 月 24 日 06:30 UTC）的定时：洛杉矶是今天 22:30，上海是明天 14:30，各写各的当地时间，不在今天的带日期。
  for (const [timezoneId, opened, when] of [['America/Los_Angeles', '04:21', '22:30'], ['Asia/Shanghai', '20:21', '12/24 14:30']]) {
    at(`定时 ${timezoneId}`)
    const tab = await browser.newPage({ viewport: { width: 1440, height: 860 }, locale: 'zh-CN', timezoneId })
    tab.setDefaultTimeout(30_000)
    await tab.clock.setFixedTime(new Date('2026-12-23T12:00:00Z'))
    await tab.addInitScript(() => {
      window.rowFrames = new Set()
      const step = () => {
        const el = document.querySelector('[data-session-row="s_tools"]')
        if (el) window.rowFrames.add(JSON.stringify([el.querySelector('[data-testid="hold-mark"]')?.dataset.hold ?? '', el.offsetHeight, el.querySelector('.tt-row-name').offsetLeft]))
        requestAnimationFrame(step)
      }
      requestAnimationFrame(step)
    })
    await tab.goto(`${base}/actions?mock=1&mockUiMode=easy&mockWatch=timer&task=task:t_login&session=s_tools`, { waitUntil: 'load' })
    await tab.waitForSelector('[data-testid="chat-turn-end"]')
    await tab.waitForTimeout(500)
    const read = () => tab.evaluate(() => {
      const mark = (e) => e?.querySelector('[data-testid="hold-mark"]')?.dataset.hold
      const row = document.querySelector('[data-session-row="s_tools"]'), head = document.querySelector('[data-testid="companion-head-status"]'), tail = [...document.querySelectorAll('[data-testid="chat-turn-end"]')].at(-1)
      return { frames: [...window.rowFrames], row: [mark(row), row.title], head: [mark(head), head.title], tail: [mark(tail), tail.textContent] }
    })
    const first = await read()
    check(first.frames.length === 1 && first.frames[0].startsWith('["timer",'), `${timezoneId}：打开页面时成员行先后画成了几种样子 ${JSON.stringify(first.frames)}`)
    const shows = (got, parts) => { for (const [k, text] of Object.entries(parts)) check(got[k][0] === 'timer' && got[k][1].includes(text), `${timezoneId}：${k} 应是小闹钟并写「${text}」，实际 ${JSON.stringify(got[k])}`) }
    shows(first, { row: ` · 下次 ${opened} · `, head: ` · 定时 ${opened}` })
    await tab.evaluate(async () => {
      const { kite } = await import('/src/api/ws.ts')
      kite.dispatch(JSON.stringify({ type: 'session.phase', payload: { sessionId: 's_tools', runId: 'run_gate', phase: 'ready', waiting: false, at: Date.now() } }))
      kite.dispatch(JSON.stringify({ type: 'session.watchlist', payload: { sessionId: 's_tools', rev: 2, watches: [], timers: [{ id: 'tm_gate', note: '回来看看', nextAt: Date.UTC(2026, 11, 24, 6, 30), maxWakes: 3, fired: 1 }], pendingWakes: 0 } }))
      await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))
    })
    shows(await read(), { row: ` · 下次 ${when} · `, head: ` · 定时 ${when}`, tail: `，${when} 定时回来` })
    await tab.close()
  }
} catch (e) {
  failures.push(`门没跑完（停在「${stage}」）：${e instanceof Error ? e.message : String(e)}`)
  await page.screenshot({ path: path.join(out, 'error.png') }).catch(() => undefined)
}
await browser.close()
await finish(false)
