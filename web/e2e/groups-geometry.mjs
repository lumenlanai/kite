// 群聊几何与对比度门：真浏览器里打开左栏的群聊卡片和群聊页，
// ① 提示用浮层、不占位：发言失败弹出提示前、弹出时、消失后，左栏卡片、页头、消息区、输入区、成员行与右栏各块的位置与高度都不变；
// ② 你发的话靠右、Esc 收起成员菜单；
// ③ 左栏卡片不画状态边框（里面没有 .kring）；头像细圈是叠加层，有无它头像的位置与大小不变，出错那一圈对头像底色 ≥ 3:1，减少动态效果时不转；
// ④ 纪要卡在消息流里居中（左右余量差 ≤ 2px）；「查看全文」打开的是文件预览器而不是群聊弹框，表头有下载 / 存成项目预案 / 转成会话草稿 / 全屏，Esc 关闭；
// ⑤ 浅色与深色下，新增文字对底色的对比度 ≥ 4.5（不含禁用的控件）。
// 接口用 page.route 回夹具（页面是 dev server 的 mock=1 模式，群聊的数据只来自这里）。
// 用法：BASE_URL、PLAYWRIGHT_CORE_MODULE、GATE_OUT。有断言失败时退出码为 1，失败清单与截图都在 GATE_OUT。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const origin = (process.env.BASE_URL || 'http://127.0.0.1:5763').replace(/\/+$/, '')
const out = path.resolve(process.env.GATE_OUT || 'groups-gate')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
const failures = []
let checks = 0
const check = (ok, msg) => (checks++, ok || failures.push(msg))

const NOW = new Date().toISOString()
const member = (id, name, state, extra = {}) => ({ memberId: id, sessionId: `s_${id}`, machineId: 'm1', name, agent: 'claude', vendor: 'claude', state, offline: false, joinedAt: NOW, role: '', canInvite: false, joinState: '', kind: 'agent', ...extra })
const MINUTES = { topicId: 't0', title: '要不要换队列', path: '纪要/要不要换队列.md', version: 1, summary: ['结论：换队列', '分歧：迁移时机', '待定：谁来排期'] }
const GROUP = {
  groupId: 'g1', name: '架构评审', purpose: '', maxChars: 200, nextSeq: 4, rev: 9, createdAt: NOW, latestAt: NOW, unread: 0,
  members: [member('a', '小明', 'thinking'), member('b', '小红', 'queued', { waitingSince: NOW }), member('c', '阿杰', 'read'), member('d', '新人', 'joining', { joinState: 'starting' }), member('e', '老王', 'join_failed', { joinState: 'failed', joinFailCode: 'start_failed' })],
  topic: { topicId: 't1', title: '要不要换队列', state: 'discussing', round: 2, maxRounds: 5, budgetUsd: 5, usedUsd: 1.2, usageMode: 'full', startedAt: NOW },
}
const msg = (seq, kind, authorKind, text, extra = {}) => ({ seq, topicId: 't1', kind, authorKind, text, truncated: false, toAll: authorKind === 'owner', at: NOW, ...extra })
const MESSAGES = [
  msg(1, 'system', 'system', '', { meta: { code: 'topic_start', title: '要不要换队列' } }),
  msg(2, 'say', 'owner', '先说说各自倾向，不 @ 人就是问全群'),
  msg(3, 'say', 'member', '我倾向换，理由是积压时更好扩', { authorMemberId: 'a' }),
  msg(4, 'minutes', 'system', '', { authorMemberId: 'a', minutes: { path: MINUTES.path, version: MINUTES.version, summary: MINUTES.summary } }),
]
const ENDED = { ...GROUP, topic: { ...GROUP.topic, state: 'ended', endedAt: NOW }, latestMinutes: MINUTES, members: GROUP.members.slice(0, 3) }
const json = (body, status = 200) => ({ status, contentType: 'application/json', body: JSON.stringify(body) })

// 以下送进页面执行的函数必须自包含。
const measure = () => {
  const q = (s) => [...document.querySelectorAll(s)].map((e) => { const r = e.getBoundingClientRect(); return [+r.left.toFixed(1), +(r.top + scrollY).toFixed(1), +r.width.toFixed(1), +r.height.toFixed(1)] })
  return { card: q('[data-testid="ac-group-card"]'), head: q('.gp-head'), flow: q('.gp-flow'), compose: q('.gp-compose'), members: q('[data-testid="group-member"]'), aside: q('.gp-aside > section'), msgs: q('.gp-flow > *') }
}
const contrasts = (sels) => {
  const parse = (s) => { const m = s.match(/[\d.]+/g)?.map(Number) ?? [0, 0, 0, 0]; return [m[0], m[1], m[2], m[3] ?? 1] }
  const bgOf = (el) => {
    const layers = []
    for (let e = el; e; e = e.parentElement) { const c = parse(getComputedStyle(e).backgroundColor); if (c[3] > 0) layers.push(c); if (c[3] >= 0.99) break }
    let base = [255, 255, 255]
    for (const c of layers.reverse()) base = base.map((v, i) => c[i] * c[3] + v * (1 - c[3]))
    return base
  }
  const L = (c) => { const f = (v) => { v /= 255; return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4 }; return 0.2126 * f(c[0]) + 0.7152 * f(c[1]) + 0.0722 * f(c[2]) }
  const res = []
  for (const sel of sels) for (const el of document.querySelectorAll(sel)) {
    if (el.disabled || !el.textContent.trim() || getComputedStyle(el).opacity === '0') continue
    const fg = parse(getComputedStyle(el).color)
    const bg = bgOf(el)
    const mix = fg.slice(0, 3).map((v, i) => v * fg[3] + bg[i] * (1 - fg[3]))
    const [a, b] = [L(mix), L(bg)]
    res.push({ sel, text: el.textContent.trim().slice(0, 16), ratio: +((Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05)).toFixed(2) })
  }
  return res
}
const NEW_ELEMENTS = ['.gc-name b', '.gc-state', '.gc-last', '.gc-time', '.gp-head .title', '.gp-head .pill', '.gp-head .topic', '.msg .who', '.msg .where', '.msg .tx', '.mine-bubble', '.mine-meta', '.sysline', '.mcard-t', '.mcard-by', '.mcard-sum li', '.mcard-path', '.mcard .btn', '.mem .mn', '.mem .where', '.mem .ms', '.mem .badge', '.kv span', '.sh span', '.file .fn', '.gp-compose .chint']

for (const theme of ['light', 'dark']) {
  const ctx = await browser.newContext({ viewport: { width: 1366, height: 860 }, locale: 'zh-CN', colorScheme: theme })
  await ctx.addInitScript(([t]) => { try { localStorage.setItem('kite.theme', t); localStorage.setItem('kite.lang', 'zh'); localStorage.setItem('kite.conv.asideCollapsed', '0') } catch { /* 无存储时按浏览器设置 */ } }, [theme])
  const page = await ctx.newPage()
  let sendFails = true
  let ended = false
  // 失败时要能看出页面当时的样子：接口有没有被请求、页面报了什么错。
  const seen = { groupRequests: 0, errors: [] }
  page.on('pageerror', (e) => seen.errors.push(String(e.message).slice(0, 200)))
  page.on('console', (m) => { if (m.type() === 'error') seen.errors.push(m.text().slice(0, 200)) })
  // 只拦接口路径：不能写成 **/api/groups**，那会把 dev server 的模块文件 /src/api/groups.ts 一起拦掉。
  await page.route(/\/api\/groups(\/|\?|$)/, (r) => {
    seen.groupRequests++
    const { pathname } = new URL(r.request().url())
    const method = r.request().method()
    const grp = ended ? ENDED : GROUP
    if (method === 'POST' && pathname.endsWith('/messages')) return r.fulfill(sendFails ? json({ code: 'topic_not_open' }, 409) : json(msg(5, 'say', 'owner', '好', { toAll: true })))
    if (pathname.endsWith('/messages')) return r.fulfill(json({ messages: MESSAGES }))
    if (pathname.endsWith('/files/content')) return r.fulfill({ status: 200, contentType: 'text/markdown; charset=utf-8', body: '# 要不要换队列\n\n## 摘要\n\n- 结论：换队列\n' })
    if (pathname.endsWith('/files')) return r.fulfill(json([]))
    if (pathname.endsWith('/groups/g1')) return r.fulfill(json(grp))
    return r.fulfill(json([grp]))
  })
  await page.route(/\/api\/plans(\/|\?|$)/, (r) => r.fulfill(json([])))
  try {
    await page.goto(`${origin}/actions?mock=1`, { waitUntil: 'load' })
    await page.getByTestId('ac-group-card').first().waitFor({ timeout: 40_000 })
    await page.getByTestId('ac-group-card').first().click({ timeout: 20_000 })
    await page.getByTestId('group-pane').waitFor({ timeout: 20_000 })
    await page.getByTestId('group-msg-mine').waitFor({ timeout: 10_000 })
    await page.evaluate(() => document.fonts.ready)
    await page.waitForTimeout(600)

    // 成员的每一种状态都有一行；你发的话靠右、成员的靠左。
    const pillsText = await page.getByTestId('group-member').evaluateAll((rs) => rs.map((r) => r.querySelector('[data-testid="group-member-pill"]')?.textContent?.trim() ?? ''))
    check(JSON.stringify(pillsText) === JSON.stringify(['在想', '排队中', '已读', '入群中', '没开起来']), `${theme}: 成员状态胶囊不对 ${JSON.stringify(pillsText)}`)
    const side = await page.evaluate(() => {
      const flow = document.querySelector('.gp-flow')
      const f = flow.getBoundingClientRect()
      const c = document.querySelector('.gp-compose').getBoundingClientRect()
      const mine = document.querySelector('[data-testid="group-msg-mine"] .mine-bubble').getBoundingClientRect()
      const other = document.querySelector('[data-testid="group-msg"] .tx').getBoundingClientRect()
      // 消息区正文的左缘与输入区的左缘同在对话页那一栏里。
      const contentLeft = f.left + parseFloat(getComputedStyle(flow).paddingLeft)
      return { mineRight: c.right - mine.right, mineLeft: mine.left - f.left, otherLeft: other.left - f.left, aligned: Math.abs(contentLeft - c.left) }
    })
    check(side.mineRight < 40 && side.mineLeft > side.otherLeft + 100, `${theme}: 你的发言没有靠右 ${JSON.stringify(side)}`)
    check(side.aligned <= 1, `${theme}: 消息区与输入区没有对齐在同一栏 ${JSON.stringify(side)}`)
    await page.screenshot({ path: path.join(out, `${theme}-pane.png`) })

    // 与对话页的左右边界一致：1440 与 390 两种宽度下，群聊页的页头、消息区、输入区排在对话页同一栏里（栏宽、栏距、栏内留白）。
    // 期望值按对话页的规则独立算：不到 780 占满、留白 16；否则栏宽 = min(860, 宽 − 96)、居中、留白 20。
    if (theme === 'light') {
      const want = (w) => (w < 780 ? { left: 0, right: 0, pad: 16 } : (() => { const col = Math.min(860, w - 96); const left = Math.round((w - col) / 2); return { left, right: w - left - col, pad: 20 } })())
      const edges = ([mainSel, colSel, boxSel]) => {
        const m = document.querySelector(mainSel)
        const mr = m.getBoundingClientRect()
        const c = document.querySelector(colSel)
        const cr = c.getBoundingClientRect()
        const b = document.querySelector(boxSel).getBoundingClientRect()
        return { w: m.clientWidth, left: cr.left - mr.left, right: mr.right - cr.right, pad: parseFloat(getComputedStyle(c).paddingLeft), boxLeft: b.left - mr.left, boxRight: mr.right - b.right }
      }
      for (const vp of [{ width: 1440, height: 900 }, { width: 390, height: 844 }]) {
        const tag = `${vp.width}`
        await page.setViewportSize(vp)
        await page.waitForTimeout(500)
        const gp = await page.evaluate(edges, ['.gp-main', '.gp-head', '.gp-compose'])
        const w = want(gp.w)
        check(Math.abs(gp.left - w.left) <= 1 && Math.abs(gp.right - w.right) <= 1 && gp.pad === w.pad, `${tag}: 群聊页的栏与对话页的规则不一致 ${JSON.stringify({ gp, w })}`)
        check(Math.abs(gp.boxLeft - (w.left + w.pad)) <= 1 && Math.abs(gp.boxRight - (w.right + w.pad)) <= 1, `${tag}: 输入区没有排进对话栏 ${JSON.stringify({ gp, w })}`)
        const cp = await ctx.newPage()
        await cp.setViewportSize(vp)
        await cp.goto(`${origin}/actions?${new URLSearchParams({ mock: '1', task: 'task:t_login', session: 's_lead', chatDemo: 'dsh-layout' })}`)
        const composer = cp.getByTestId('chat-composer')
        const easy = cp.getByTestId('uimode-pick-easy')
        const toChat = cp.getByTestId('stage-to-chat')
        const more = cp.getByTestId('stage-more')
        await composer.or(easy).or(toChat).or(more).first().waitFor({ timeout: 30_000 })
        if (await easy.isVisible()) await easy.click()
        if (!(await composer.isVisible()) && (await more.isVisible())) await more.click()
        if (await toChat.isVisible()) await toChat.click()
        await composer.waitFor({ timeout: 30_000 })
        await cp.waitForTimeout(500)
        const chat = await cp.evaluate(edges, ['.chv', '.chv-foot .chv-col', '[data-testid="chat-composer"]'])
        const cw = want(chat.w)
        check(Math.abs(chat.left - cw.left) <= 1 && Math.abs(chat.right - cw.right) <= 1 && chat.pad === cw.pad, `${tag}: 对话页的栏与规则不一致 ${JSON.stringify({ chat, cw })}`)
        await cp.close()
      }
      await page.setViewportSize({ width: 1366, height: 860 })
      await page.waitForTimeout(300)
    }

    // 提示不占位：发送被拒 → 浮层提示出现 → 消失，前后版面一致，页内没有多出节点。
    const before = JSON.stringify(await page.evaluate(measure))
    const kids = await page.evaluate(() => document.querySelector('.gp-flow').children.length)
    await page.getByTestId('group-draft').fill('这条会被拒')
    await page.getByTestId('group-send').click()
    await page.getByTestId('toast').first().waitFor({ timeout: 10_000 })
    const during = JSON.stringify(await page.evaluate(measure))
    check(during === before, `${theme}: 提示弹出时版面变了 ${before} → ${during}`)
    check(await page.evaluate(() => !document.querySelector('.gp .toast')), `${theme}: 提示出现在页面内`)
    await page.screenshot({ path: path.join(out, `${theme}-toast.png`) })
    await page.getByTestId('toast').first().waitFor({ state: 'detached', timeout: 15_000 })
    const after = JSON.stringify(await page.evaluate(measure))
    check(after === before, `${theme}: 提示消失后版面变了 ${before} → ${after}`)
    check((await page.evaluate(() => document.querySelector('.gp-flow').children.length)) === kids, `${theme}: 消息区多了节点`)
    sendFails = false

    // 成员菜单：Esc 收起。
    await page.getByTestId('group-member-more').first().click()
    await page.getByTestId('group-member-menu').waitFor({ timeout: 5000 })
    await page.screenshot({ path: path.join(out, `${theme}-menu.png`) })
    await page.keyboard.press('Escape')
    await page.getByTestId('group-member-menu').waitFor({ state: 'detached', timeout: 5000 })

    // 状态表达：左栏卡片不画状态边框；头像细圈是叠加层（有无它头像的位置与大小不变），出错那一圈对头像底色 ≥ 3:1，减少动态效果时不转。
    // 卡片自己不画状态边框：卡片里只有成员头像上的细圈（在 .gav 里面），没有别的 .kring。
    check(await page.evaluate(() => document.querySelectorAll('.gc-row, .ac-item, .ts-item').length >= 1 && ![...document.querySelectorAll('.gc-row .kring, .ac-item .kring, .ts-item .kring')].some((e) => !e.closest('.gav'))), `${theme}: 左栏卡片里出现了状态边框`)
    const avatars = () => page.evaluate(() => [...document.querySelectorAll('.gp-aside .gav')].map((e) => { const r = e.getBoundingClientRect(); return [r.left, r.top, r.width, r.height].map((v) => +v.toFixed(1)) }))
    const rings = await page.evaluate(() => [...document.querySelectorAll('.gp-aside .kring')].map((e) => e.dataset.ring))
    check(JSON.stringify(rings) === JSON.stringify(['run', 'run', 'bad']), `${theme}: 头像细圈取值不对 ${JSON.stringify(rings)}`)
    const withRing = JSON.stringify(await avatars())
    await page.addStyleTag({ content: '.kring { display: none !important }' })
    check(JSON.stringify(await avatars()) === withRing, `${theme}: 头像细圈把头像的位置或大小挤动了`)
    const badLum = await page.evaluate(() => {
      const L = (c) => { const f = (v) => { v /= 255; return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4 }; return 0.2126 * f(c[0]) + 0.7152 * f(c[1]) + 0.0722 * f(c[2]) }
      const rgb = (v) => { const probe = document.createElement('i'); probe.style.color = v; document.body.append(probe); const m = getComputedStyle(probe).color.match(/[\d.]+/g).map(Number); probe.remove(); return m }
      const gav = document.querySelector('.gp-aside .gav')
      const a = L(rgb('var(--vermilion)'))
      const b = L(rgb(getComputedStyle(gav).backgroundColor))
      return +((Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05)).toFixed(2)
    })
    check(badLum >= 3, `${theme}: 出错细圈对头像底色的对比度 ${badLum} < 3`)
    await page.addStyleTag({ content: '.kring { display: block !important }' })
    check(await page.evaluate(() => getComputedStyle(document.querySelector('.kring[data-ring="run"]')).animationName !== 'none'), `${theme}: 在想的细圈没有动画`)
    await page.emulateMedia({ reducedMotion: 'reduce' })
    check(await page.evaluate(() => getComputedStyle(document.querySelector('.kring[data-ring="run"]')).animationName === 'none'), `${theme}: 减少动态效果下细圈仍有动画`)
    await page.emulateMedia({ reducedMotion: 'no-preference' })

    // 纪要卡：消息流里居中的系统消息，宽度不超过 520px，左右余量差 ≤ 2px。
    const mc = await page.evaluate(() => {
      const f = document.querySelector('.gp-flow')
      const c = document.querySelector('[data-testid="group-minutes-card"]').getBoundingClientRect()
      const st = getComputedStyle(f)
      const l = f.getBoundingClientRect().left + f.clientLeft + parseFloat(st.paddingLeft)
      const r = f.getBoundingClientRect().left + f.clientLeft + f.clientWidth - parseFloat(st.paddingRight)
      return { left: c.left - l, right: r - c.right, width: c.width }
    })
    check(Math.abs(mc.left - mc.right) <= 2 && mc.width <= 521, `${theme}: 纪要卡没有居中或太宽 ${JSON.stringify(mc)}`)

    // 对比度。
    const rs = await page.evaluate(contrasts, NEW_ELEMENTS)
    check(rs.length >= 12, `${theme}: 量到的文字太少 ${rs.length}`)
    for (const r of rs) check(r.ratio >= 4.5, `${theme}: ${r.sel}「${r.text}」对比度 ${r.ratio} < 4.5`)

    // 话题结束后：「查看全文」打开的是文件预览器（不是群聊弹框），表头有下载 / 存成项目预案 / 转成会话草稿 / 全屏，Esc 关闭；卡上的第三行是纪要摘要。
    ended = true
    await page.reload({ waitUntil: 'load' })
    await page.getByTestId('ac-group-card').first().waitFor({ timeout: 60_000 })
    check((await page.getByTestId('ac-group-card').first().locator('.gc-last').textContent()).trim() === '纪要 · 结论：换队列', `${theme}: 话题结束后卡片第三行不是纪要摘要`)
    await page.getByTestId('ac-group-card').first().click()
    await page.getByTestId('group-minutes-open').click({ timeout: 20_000 })
    await page.getByTestId('file-preview-modal').waitFor({ timeout: 10_000 })
    check((await page.locator('.gm-mask').count()) === 0, `${theme}: 全文打开的是群聊弹框`)
    const heads = await page.locator('[data-testid="file-preview-modal"] .fp-head .fp-btn').allTextContents()
    for (const want of ['下载', '存成项目预案', '转成会话草稿', '全屏']) check(heads.map((s) => s.trim()).includes(want), `${theme}: 预览器表头缺「${want}」${JSON.stringify(heads)}`)
    await page.getByText('结论：换队列').first().waitFor({ timeout: 10_000 })
    const ps = await page.evaluate(contrasts, ['[data-testid="file-preview-modal"] .fp-head .fp-btn', '[data-testid="file-preview-modal"] .fp-name'])
    for (const r of ps) check(r.ratio >= 4.5, `${theme}: 预览器 ${r.sel}「${r.text}」对比度 ${r.ratio} < 4.5`)
    await page.screenshot({ path: path.join(out, `${theme}-doc.png`) })
    await page.keyboard.press('Escape')
    await page.getByTestId('file-preview-modal').waitFor({ state: 'detached', timeout: 5000 })
  } catch (e) {
    const where = await page.evaluate(() => ({ url: location.pathname + location.search, cards: document.querySelectorAll('[data-testid="ac-group-card"]').length, items: document.querySelectorAll('.ac-item, .ts-item').length, text: document.body.innerText.slice(0, 160) })).catch(() => ({}))
    failures.push(`${theme}: ${e.message.split('\n')[0]} ${JSON.stringify({ ...seen, errors: seen.errors.slice(0, 4), ...where })}`)
    await page.screenshot({ path: path.join(out, `${theme}-error.png`) }).catch(() => undefined)
  }
  await ctx.close()
}
await browser.close()
await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures }, null, 2))
console.log(`群聊几何门：${checks} 条断言，${failures.length} 条失败`)
failures.forEach((f) => console.log(`  ✗ ${f}`))
process.exit(failures.length ? 1 : 0)
