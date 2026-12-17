// 对话持续收到新消息时的性能门：真浏览器（Chromium 1366×860）里把一段真实长对话的录制样本（保形脱敏）按拍回放，
// 看主线程长任务与组件重渲染。在 dev mock 页上运行：BASE_URL、PLAYWRIGHT_CORE_MODULE、GATE_OUT（输出目录）。有断言失败时退出码为 1。
//   J1 回放窗口内单次长任务 ≤ 50ms，且回放期间新库 meta 里出现了本对话的键（缓存写入这条路真的走过）
//   J2 每拍行级组件重渲染合计 ≤ 2 + 本拍发出的条目数，且最后一拍的行真的上屏
//   J3 回放期间 ChatView 重渲染 ≤ 2 × 拍数（一条新消息最多两遍：新行上屏一遍，滑出尾部的那一行卸成占位块一遍）
//   J4 回放结束静置 3 秒，ChatView 与行级组件（不含子任务行）重渲染 = 0
// 阈值是这里的常量，不取自被测代码；每项指标跑 3 遍取最好的一遍；浏览器里预置约 20–40MB 的旧缓存，模拟长期使用的用户。
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { gunzipSync } from 'node:zlib'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5761'
const out = path.resolve(process.env.GATE_OUT || 'chat-stream-perf-gate')
const fixturePath = path.join(path.dirname(fileURLToPath(import.meta.url)), 'fixtures', 'chat-replay.json.gz')
await mkdir(out, { recursive: true })

const MAX_LONG_TASK_MS = 50
const ROW_SLACK = 2
const PASSES = 3
const QUIET_MS = 3000
const ROW_COMPONENTS = ['ChatActionRow', 'ChatRunningRow', 'ChatThought', 'ChatNotice', 'ChatUserBubble', 'ChatQuestionCard', 'ChatWaitingCard', 'ModelStopLine', 'MarkdownRenderer', 'ChatSubtaskLine']
const QUIET_ROW_COMPONENTS = ROW_COMPONENTS.filter((c) => c !== 'ChatSubtaskLine')
const SESSIONS = 60
const CPU = Number(process.env.GATE_CPU_THROTTLE || 1)
const PER_SESSION = 600

const fixture = gunzipSync(await readFile(fixturePath))
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true })

// 页面里收集：longtask 与 Vue 的组件渲染 / 挂载计时（measure）。
const collector = () => {
  window.__perf = { long: [], meas: [] }
  const take = (list) => {
    for (const e of list) {
      if (e.entryType === 'longtask') window.__perf.long.push({ s: e.startTime, d: e.duration })
      else if (/ (render|mount)$/.test(e.name)) window.__perf.meas.push([e.name, e.startTime])
    }
  }
  const watch = (type) => {
    try {
      const po = new PerformanceObserver((l) => take(l.getEntries()))
      po.observe({ type, buffered: true })
      return po
    } catch {
      return null
    }
  }
  const observers = [watch('longtask'), watch('measure')]
  window.__perfFlush = () => observers.forEach((o) => o && take(o.takeRecords()))
}

// 在同源静态页里向新旧两个库各写 24 段缓存对话（与真实缓存同形：连续 600 条的对象数组），模拟长期使用的用户。
async function preload(page) {
  await page.goto(new URL('/icons/chat/arrow-down.svg', origin).href)
  return page.evaluate(async ({ sessions, per }) => {
    const j = await (await fetch('/__perf/fixture.json')).json()
    const items = Array.isArray(j) ? j : j.items
    const size = (it) => (it.text?.length ?? 0) + (it.prompt?.length ?? 0) + (it.detail?.length ?? 0) + (it.result?.preview?.length ?? 0)
    const values = []
    for (let k = 0; k < sessions; k++) {
      const from = Math.floor((k * Math.max(0, items.length - per)) / (sessions - 1))
      const slice = items.slice(from, from + per)
      values.push([`preload:s${k}:live`, { v: 2, epoch: 'e', rev: 1, lastSeq: slice.at(-1).seq, olderSeq: slice[0].seq, support: null, items: slice, record: null, bytes: slice.reduce((n, it) => n + size(it), 0), usedAt: Date.now() - (k + 1) * 60_000 }])
    }
    const open = (name, stores) => new Promise((resolve, reject) => {
      const req = indexedDB.open(name, 1)
      req.onupgradeneeded = () => stores.forEach((s) => req.result.createObjectStore(s))
      req.onsuccess = () => resolve(req.result)
      req.onerror = () => reject(req.error)
    })
    const fill = (db, stores, put) => new Promise((resolve, reject) => {
      const tx = db.transaction(stores, 'readwrite')
      for (const [key, v] of values) put(tx, key, v)
      tx.oncomplete = () => (db.close(), resolve())
      tx.onerror = () => reject(tx.error)
    })
    await fill(await open('kite-conv-cache', ['entries']), ['entries'], (tx, k, v) => tx.objectStore('entries').put(v, k))
    await fill(await open('kite-conv-cache-v2', ['entries', 'meta']), ['entries', 'meta'], (tx, k, v) => (tx.objectStore('entries').put(v, k), tx.objectStore('meta').put({ bytes: v.bytes, usedAt: v.usedAt }, k)))
    return { items: items.length, bytes: values.reduce((n, [, v]) => n + v.bytes, 0), json: values.reduce((n, [, v]) => n + JSON.stringify(v).length, 0) }
  }, { sessions: SESSIONS, per: PER_SESSION })
}

// 某个时间段里某组件的重渲染次数 = render 条数 − mount 条数（新挂上的组件不算重渲染）。
function renders(meas, comp, from, to) {
  let n = 0
  for (const [name, t] of meas) {
    if (t < from || t >= to) continue
    if (name === `<${comp}> render`) n++
    else if (name === `<${comp}> mount`) n--
  }
  return n
}
function rendersByComponent(meas, from, to) {
  const by = {}
  for (const [name, t] of meas) {
    if (t < from || t >= to) continue
    const m = /^<(.+)> (render|mount)$/.exec(name)
    if (m) by[m[1]] = (by[m[1]] ?? 0) + (m[2] === 'render' ? 1 : -1)
  }
  return Object.fromEntries(Object.entries(by).filter(([, n]) => n > 0))
}

// 现场快照（失败时用来看清为什么）：滚动位置、挂着的行与占位块、状态行，以及 ChatView 的跟随状态。
function sceneOf() {
  const sc = document.querySelector('[data-testid="chat-scroll"]')
  const c = sc?.__vueParentComponent
  const st = c?.setupState ?? {}
  const pr = c?.props ?? {}
  const keys = [...document.querySelectorAll('[data-row-key]')].map((e) => e.getAttribute('data-row-key'))
  return { scrollTop: sc?.scrollTop, scrollHeight: sc?.scrollHeight, clientHeight: sc?.clientHeight, rows: keys.length, tail: keys.slice(-3), gaps: document.querySelectorAll('[data-testid="chat-gap"]').length, working: !!document.querySelector('[data-testid="chat-working"]'), away: st.away, released: st.released, holdFollow: st.holdFollow, detached: pr.detached, newerMore: pr.newerMore, olderMore: pr.olderMore, entries: pr.entries?.length }
}

async function onePass(index) {
  const context = await browser.newContext({ viewport: { width: 1366, height: 860 }, locale: 'zh-CN' })
  await context.route('**/__perf/fixture.json', (route) => route.fulfill({ status: 200, contentType: 'application/json', body: fixture }))
  await context.addInitScript(collector)
  const page = await context.newPage()
  if (CPU > 1) await (await context.newCDPSession(page)).send('Emulation.setCPUThrottlingRate', { rate: CPU })
  // opsEligible=1 的演示账号会弹新手引导遮罩：出现时点「跳过」，不挡后面的点击。
  await page.addLocatorHandler(page.locator('.tut-skip'), (skip) => skip.click())
  const loaded = await preload(page)
  const url = new URL('/actions', origin)
  url.search = new URLSearchParams({ mock: '1', opsEligible: '1', task: 'task:t_login', session: 's_lead', chatDemo: 'perf-large', chatReplay: '1', chatReplayDelay: '10000', chatWindow: '1200', vuePerf: '1' })
  await page.goto(url.href)
  const composer = page.getByTestId('chat-composer')
  const easy = page.getByTestId('uimode-pick-easy')
  const toChat = page.getByTestId('stage-to-chat')
  const more = page.getByTestId('stage-more')
  await composer.or(easy).or(toChat).or(more).first().waitFor({ timeout: 90000 })
  if (await easy.isVisible()) await easy.click()
  if (!(await composer.isVisible()) && (await more.isVisible())) await more.click()
  if (await toChat.isVisible()) await toChat.click()
  await composer.waitFor({ timeout: 90000 })
  // 回放开始前停在最新一条（与用户停在底部一样）：贴到底并等尾部那一行真的挂上，再让回放开始（回放延迟 10 秒）。
  await page.waitForFunction(() => {
    const sc = document.querySelector('[data-testid="chat-scroll"]')
    if (sc) sc.scrollTop = sc.scrollHeight
    return !!document.querySelector('[data-testid="chat-rows"]')?.lastElementChild?.classList.contains('chv-row')
  }, null, { timeout: 9000, polling: 150 })
  await page.waitForTimeout(500)
  const sceneBefore = await page.evaluate(sceneOf)
  // 观测器自检：页里故意占 120ms，长任务观测器必须记到，否则「长任务 0」不可信。
  // 占用放在页面自己的定时器任务里：直接在 evaluate 里空转走的是调试协议的执行通道，
  // 不算页面的事件循环任务，观测器看不到。起止各打一个标记，判定时按标记认出这一条，不按时长猜。
  await page.evaluate(() => new Promise((resolve) => setTimeout(() => {
    performance.mark('kite-perf-probe-start')
    for (const t = performance.now(); performance.now() - t < 120;);
    performance.mark('kite-perf-probe-end')
    resolve()
  }, 0)))
  await page.waitForFunction(() => window.__kiteReplay?.started, null, { timeout: 120000 })
  await page.waitForFunction(() => window.__kiteReplay.done, null, { timeout: 180000, polling: 200 })
  // 最后一拍上屏之后再静置 3 秒（此时最后一轮仍在进行）。
  const lastAt = await page.evaluate(() => window.__kiteReplay.tickAt.at(-1))
  const quietFrom = lastAt + 600
  const wait = quietFrom + QUIET_MS - (await page.evaluate(() => performance.now()))
  if (wait > 0) await page.waitForTimeout(wait + 100)
  const data = await page.evaluate(async () => {
    window.__perfFlush()
    const keys = await new Promise((resolve) => {
      const req = indexedDB.open('kite-conv-cache-v2')
      req.onerror = () => resolve([])
      req.onsuccess = () => {
        const db = req.result
        if (!db.objectStoreNames.contains('meta')) return resolve([])
        const get = db.transaction('meta', 'readonly').objectStore('meta').getAllKeys()
        get.onsuccess = () => (db.close(), resolve(get.result.map(String)))
        get.onerror = () => resolve([])
      }
    })
    const r = window.__kiteReplay
    const mark = (name) => performance.getEntriesByName(name, 'mark')[0]?.startTime ?? null
    const probe = { from: mark('kite-perf-probe-start'), to: mark('kite-perf-probe-end') }
    return { long: window.__perf.long, meas: window.__perf.meas, probe, replay: { ticks: r.ticks, tickAt: r.tickAt, tickItems: r.tickItems, replies: r.replies, lastKey: r.lastKey }, metaKeys: keys }
  })
  const lastRowShown = await page.locator(`[data-row-key="${data.replay.lastKey}"]`).count()
  // 未过时的现场：滚动位置、挂着的行与占位块、状态行，失败时用来看清为什么。
  const scene = await page.evaluate(sceneOf)
  await page.screenshot({ path: path.join(out, `pass${index}-end.png`) })
  await context.close()

  const { tickAt, tickItems, replies, ticks } = data.replay
  const winFrom = tickAt[0]
  const winTo = tickAt.at(-1) + 1000
  // 探针那一条长任务：起止把两个标记都包住（长任务时间戳按毫秒取整，两头各留 1ms）。它是门自己注入的，不计入 J1。
  const probeTask = data.probe.from === null || data.probe.to === null ? undefined : data.long.find((l) => l.s <= data.probe.from + 1 && l.s + l.d >= data.probe.to - 1)
  const longs = data.long.filter((l) => l !== probeTask && l.s >= winFrom && l.s <= winTo).sort((a, b) => b.d - a.d)
  const rowSum = (from, to, list) => list.reduce((n, c) => n + renders(data.meas, c, from, to), 0)
  let worstOver = -Infinity
  let worst = null
  for (let i = 0; i < ticks; i++) {
    const to = tickAt[i + 1] ?? winTo - 750
    const n = rowSum(tickAt[i], to, ROW_COMPONENTS)
    const over = n - (ROW_SLACK + tickItems[i])
    if (over > worstOver) [worstOver, worst] = [over, { tick: i, count: n, budget: ROW_SLACK + tickItems[i], by: rendersByComponent(data.meas, tickAt[i], to) }]
  }
  const chatView = renders(data.meas, 'ChatView', winFrom, winTo)
  const quietEnd = quietFrom + QUIET_MS
  return {
    pass: index,
    preload: loaded,
    ticks,
    replies,
    longestTaskMs: longs[0]?.d ?? 0,
    observerSawProbe: probeTask !== undefined,
    probeMs: data.probe.from === null || data.probe.to === null ? null : Math.round(data.probe.to - data.probe.from),
    probeTaskMs: probeTask ? Math.round(probeTask.d) : null,
    allLongMs: data.long.map((l) => Math.round(l.d)).sort((a, b) => b - a).slice(0, 6),
    cpu: CPU,
    topLongTasks: longs.slice(0, 3).map((l) => ({ start: Math.round(l.s), ms: Math.round(l.d), renders: rendersByComponent(data.meas, l.s - 100, l.s + l.d + 100) })),
    metaHasConversationKey: data.metaKeys.some((k) => !k.startsWith('preload:')),
    metaKeys: data.metaKeys.length,
    rowOverBudgetWorst: worstOver,
    worstTick: worst,
    chatViewRenders: chatView,
    chatViewBudget: 2 * ticks,
    quietChatView: renders(data.meas, 'ChatView', quietFrom, quietEnd),
    quietRows: rowSum(quietFrom, quietEnd, QUIET_ROW_COMPONENTS),
    quietByComponent: rendersByComponent(data.meas, quietFrom, quietEnd),
    lastRowShown: lastRowShown > 0,
    scene,
    sceneBefore,
    lastKey: data.replay.lastKey,
    tickRenders: [5, 20, 34, 36, 40].map((i) => data.meas.filter(([n, t]) => t >= tickAt[i] && t < tickAt[i + 1] && /^<(ChatPane|ChatView|ChatWorkingLine|ChatUserBubble|MarkdownRenderer|ChatActionRow)> /.test(n)).map(([n, t]) => `${Math.round(t - tickAt[i])}ms ${n}`)),
    quietEntries: data.meas.filter(([, t]) => t >= quietFrom && t < quietEnd).slice(0, 40).map(([n, t]) => `${Math.round(t - quietFrom)}ms ${n}`),
  }
}

const passes = []
await onePass(0) // 预热：开发服务器第一次出页面会预构建依赖、可能整页重载，这一遍不计入
for (let i = 1; i <= PASSES; i++) {
  const r = await onePass(i)
  passes.push(r)
  console.log(`pass ${i}: ${JSON.stringify({ ...r, topLongTasks: undefined, worstTick: undefined })}`)
}
// 新内容没有上屏的那一遍（页面没停在最新一条）里，渲染次数没有可比性：J2 / J3 只在上屏了的几遍里取最好的一遍。
const landed = passes.filter((p) => p.lastRowShown)
const best = (f, list = passes) => (list.length ? Math.min(...list.map(f)) : Infinity)
const best1 = best((p) => p.longestTaskMs)
const best2 = best((p) => p.rowOverBudgetWorst, landed)
const best3 = best((p) => p.chatViewRenders - p.chatViewBudget, landed)
const bestQuietView = best((p) => p.quietChatView)
const bestQuietRows = best((p) => p.quietRows)
const failures = []
const check = (ok, msg) => { if (!ok) failures.push(msg) }
check(best1 <= MAX_LONG_TASK_MS, `J1 回放窗口内单次长任务最好一遍仍有 ${best1.toFixed(1)}ms（上限 ${MAX_LONG_TASK_MS}ms）；三遍 ${passes.map((p) => p.longestTaskMs.toFixed(1)).join(' / ')}；最长几个任务与对应时段的组件渲染：${JSON.stringify(passes.map((p) => p.topLongTasks))}`)
check(passes.every((p) => p.observerSawProbe), 'J1 长任务观测器没有记到页里故意占的 120ms，门不可信')
check(passes.every((p) => p.metaHasConversationKey), 'J1 回放期间新库 meta 里没有出现本对话的键（缓存写入没有走过）')
check(best2 <= 0, `J2 有一拍行级组件重渲染超过 2 + 本拍条目数：最好一遍最多超 ${best2}；${JSON.stringify(passes.map((p) => p.worstTick))}`)
check(landed.length > 0, `J2 三遍里没有一遍在最后一拍后把 lastKey（${passes[0].lastKey}）那一行送上屏：${JSON.stringify(passes.map((p) => p.scene))}`)
check(best3 <= 0, `J3 回放期间 ChatView 重渲染 ${passes.map((p) => `${p.chatViewRenders}/${p.chatViewBudget}`).join(' / ')}（渲染次数 / 2×拍数），最好一遍仍超 ${best3}`)
check(bestQuietView === 0 && bestQuietRows === 0, `J4 静置 ${QUIET_MS / 1000} 秒仍有重渲染：ChatView ${bestQuietView}、行级组件 ${bestQuietRows}；${JSON.stringify(passes.map((p) => p.quietByComponent))}`)
// ── J5 / J6：同步浮层不占位、翻页只认滚动意图（阈值与期望都是这里的字面量）──
//   J5a ?chatTailHold=1 首屏后 1 秒内出现 chat-sync-pill（pending、position:absolute）  J5b 浮层出现与消失前后每一行的位置与高度逐像素相等
//   J5c 尾巴被压住、阶段在跑时 chat-working 可见  J5d ?chatTailHold=fail 落成 failed、带「重试」、各行不动
//   J6a 被卸掉的一侧静置 5 秒不再发请求  J6b 在顶部一次向上手势（3 个 wheel，间隔 50ms）older 恰好 +1，之后 2 秒不再变  J6c 内容不够滚时同样 +1
async function openChat(search) {
  const context = await browser.newContext({ viewport: { width: 1366, height: 860 }, locale: 'zh-CN' })
  const page = await context.newPage()
  await page.addLocatorHandler(page.locator('.tut-skip'), (skip) => skip.click())
  await page.addInitScript(() => {
    window.__rows = () => {
      const rows = Object.fromEntries([...document.querySelectorAll('[data-testid="chat-rows"] .chv-row[data-row-key]')].map((e) => [e.dataset.rowKey, [e.offsetTop, e.offsetHeight]]))
      return Object.keys(rows).length > 3 ? { pill: !!document.querySelector('[data-testid="chat-sync-pill"]'), rows } : null
    }
  })
  await page.goto(new URL(`/actions?${new URLSearchParams({ mock: '1', opsEligible: '1', task: 'task:t_login', session: 's_lead', ...search })}`, origin).href)
  const [composer, easy, toChat, more] = ['chat-composer', 'uimode-pick-easy', 'stage-to-chat', 'stage-more'].map((id) => page.getByTestId(id))
  await composer.or(easy).or(toChat).or(more).first().waitFor({ timeout: 90000 })
  if (await easy.isVisible()) await easy.click()
  if (!(await composer.isVisible()) && (await more.isVisible())) await more.click()
  if (await toChat.isVisible()) await toChat.click()
  await composer.waitFor({ timeout: 90000 })
  return { context, page }
}
const sameRows = (a, b) => { const ks = Object.keys(a).filter((k) => k in b); return ks.length > 3 && ks.every((k) => a[k][0] === b[k][0] && a[k][1] === b[k][1]) }
async function j5(mode) {
  const { context, page } = await openChat({ chatTailHold: mode })
  const pill = page.getByTestId('chat-sync-pill')
  const before = await (await page.waitForFunction(() => { const r = window.__rows(); return r && !r.pill ? r : false }, null, { timeout: 60000, polling: 25 })).jsonValue()
  const state = mode === 'fail' ? 'failed' : 'pending'
  await page.waitForFunction((st) => document.querySelector('[data-testid="chat-sync-pill"]')?.dataset.state === st, state, { timeout: mode === 'fail' ? 30000 : 1000 })
  const during = (await page.evaluate(() => window.__rows())).rows
  const abs = await pill.evaluate((e) => getComputedStyle(e).position)
  check(abs === 'absolute', `J5a 浮层 position 应为 absolute，实际 ${abs}（${mode}）`)
  check(sameRows(before.rows, during), `J5b 浮层出现后行位置或高度变了（${mode}）：${JSON.stringify([before.rows, during])}`)
  check(await page.getByTestId('chat-working').isVisible(), `J5c 阶段在跑、尾巴没到时 chat-working 不可见（${mode}）`)
  await page.screenshot({ path: path.join(out, `j5-pill-${state}.png`) })
  if (mode === 'fail') check((await page.getByTestId('chat-sync-retry').count()) === 1, 'J5d failed 态没有「重试」按钮')
  else {
    await page.evaluate(() => window.__kiteReleaseTail())
    await pill.waitFor({ state: 'detached', timeout: 5000 })
    check(sameRows(before.rows, (await page.evaluate(() => window.__rows())).rows), 'J5b 浮层消失后各行与出现前不一致')
  }
  await context.close()
}
async function j6(search, tag, scrollable) {
  const { context, page } = await openChat(search)
  const counts = () => page.evaluate(() => ({ ...window.__kiteConvRequests }))
  const held = () => page.evaluate(() => document.querySelector('[data-testid="chat-scroll"]').__vueParentComponent.props.olderHeld === true)
  // 首屏的行渲染出来再量（composer 出现时对话还可能没取回来）。
  await page.waitForFunction((n) => document.querySelectorAll('[data-testid="chat-rows"] .chv-row[data-row-key]').length >= n, scrollable ? 30 : 3, { timeout: 60000 })
  const dist = await page.evaluate(() => { const e = document.querySelector('[data-testid="chat-scroll"]'); return e.scrollHeight - e.clientHeight })
  check(scrollable ? dist > 0 : dist <= 0, `${tag} 内容${scrollable ? '应当' : '不应'}有可滚距离，实际 ${dist}px`)
  const until = Date.now() + 60000
  while (!(await held()) && Date.now() < until) {
    // 取回来的更早的页多是隐藏条目、不添行，对话区不会自己再量一次：每轮补发一个滚动事件，让它按当下的缓存边缘再判断要不要预取。
    await page.evaluate(() => { const e = document.querySelector('[data-testid="chat-scroll"]'); e.scrollTop = 0; e.dispatchEvent(new Event('scroll')) })
    await page.waitForTimeout(300)
  }
  check(await held(), `${tag} 滚到顶 60 秒后仍没有卸到被挡住的一侧`)
  await page.waitForTimeout(1500)
  const base = await counts()
  if (scrollable) {
    await page.waitForTimeout(5000)
    const idle = await counts()
    check(idle.older === base.older && idle.newer === base.newer, `J6a 静置 5 秒请求数变了：${JSON.stringify([base, idle])}`)
  }
  const box = await page.getByTestId('chat-scroll').boundingBox()
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2)
  for (let i = 0; i < 3; i++) { await page.mouse.wheel(0, -120); await page.waitForTimeout(50) }
  await page.waitForFunction((n) => window.__kiteConvRequests.older > n, base.older, { timeout: 10000 }).catch(() => {})
  await page.waitForTimeout(2000)
  const after = await counts()
  check(after.older === base.older + 1, `${scrollable ? 'J6b' : 'J6c'} 一次向上手势后 older 应恰好 +1：${base.older} → ${after.older}`)
  await context.close()
}
await j5('1')
await j5('fail')
await j6({ chatMockItems: '2100', chatHiddenHead: '1900' }, 'J6a/b', true)
await j6({ chatMockItems: '1700', chatHiddenHead: '1690' }, 'J6c', false)
const result = { thresholds: { maxLongTaskMs: MAX_LONG_TASK_MS, rowSlack: ROW_SLACK, quietMs: QUIET_MS }, best: { longestTaskMs: best1, rowOverBudgetWorst: best2, chatViewOverBudget: best3, quietChatView: bestQuietView, quietRows: bestQuietRows }, passes, failures }
await writeFile(path.join(out, 'result.json'), JSON.stringify(result, null, 2))
console.log(`best: ${JSON.stringify(result.best)}`)
await browser.close()
if (failures.length) {
  console.error(failures.join('\n'))
  process.exit(1)
}
console.log('chat-stream-perf: ok')
