// 「MCP 服务」区块几何门（MCS-UX，V1–V11，见各断言消息）：真浏览器里量真实面板、弹框与待决卡的几何。
// 页面是 dev server 的 mock 数据（设置 → 智能体接入）。
// 用法：pnpm dev --host 127.0.0.1 --port 5762 --strictPort & ，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5762 GATE_OUT=<目录> node e2e/mcp-services-geometry.mjs
// 有断言失败时退出码为 1，失败清单与截图都在 GATE_OUT。几何量都在打开动画结束后取。
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const base = (process.env.BASE_URL || 'http://127.0.0.1:5762').replace(/\/+$/, '')
const out = path.resolve(process.env.GATE_OUT || 'mcp-services-gate')
await mkdir(out, { recursive: true })
// 不可拆词表与前端按词断行是同一份：直接从源码里读 KEEP_WORDS，不另抄一份。
const src = await readFile(path.join(path.dirname(fileURLToPath(import.meta.url)), '../src/util/phraseSplit.ts'), 'utf8')
const KEEP = JSON.parse(/export const KEEP_WORDS = (\[[^\]]*\])/.exec(src)[1].replace(/'/g, '"'))
// 整门最多 10 分钟：超时就把已有的失败清单和停在哪一步打出来，不让 CI 作业干等到被取消。
let stage = '启动'
const at = (s) => { stage = s; console.log(`· ${s}`) }
const watchdog = setTimeout(async () => {
  console.log(`几何门超时：停在「${stage}」；已有 ${checks} 条断言，${failures.length} 条失败`)
  failures.slice(0, 60).forEach((f) => console.log(`  ✗ ${f}`))
  await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures, timeout: stage }, null, 2)).catch(() => undefined)
  process.exit(1)
}, 10 * 60_000)
const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
// 界面语言取浏览器首选语言：固定中文，断言里的文案才对得上。
const newPage = (viewport) => browser.newPage({ viewport, locale: 'zh-CN' })
const cardScroll = []
const failures = []
let checks = 0
const check = (ok, msg) => (checks++, ok || failures.push(msg))
const close = (a, b, tol = 1) => Math.abs(a - b) <= tol

const WIDE = { width: 1366, height: 860 }
const NARROW = { width: 360, height: 780 }
// 默认带 tab=mcp：不带参数时「MCP / Skills」页落在「接入」，各节的服务面板断言都要从 MCP 服务页签量起。
const mock = (q = '') => `mock=1&tab=mcp${q ? `&${q}` : ''}`
const mockBare = (q = '') => `mock=1${q ? `&${q}` : ''}`
const urlOf = (vp, q = '') => (vp === NARROW ? `${base}/settings/agents?${mock(q)}` : `${base}/actions?settings=agents&${mock(q)}`)

// 以下送进页面执行的函数必须自包含。
const settle = async (page) => {
  await page.evaluate(async () => {
    await document.fonts.ready
    // 只等有限次的动画（加载转圈这类无限循环的动画永远不会 finished）；再加 3 秒封顶，免得整门挂住。
    const finite = document.getAnimations().filter((a) => a.effect && a.effect.getComputedTiming().iterations !== Infinity)
    await Promise.race([Promise.all(finite.map((a) => a.finished.catch(() => undefined))), new Promise((r) => setTimeout(r, 3000))])
    await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))
  })
}
async function open(page, url, ready = '[data-testid="mcp-services-panel"]') {
  await page.goto(url, { waitUntil: 'load' })
  await page.waitForSelector(ready, { timeout: 60_000 })
  if (ready.includes('mcp-services-panel')) await page.waitForSelector('li.msp-row, [data-testid="mcp-empty"]', { timeout: 20_000 })
  await settle(page)
}
const rects = (page, sel) => page.evaluate((s) => [...document.querySelectorAll(s)].map((e) => { const r = e.getBoundingClientRect(); return { l: r.left + scrollX, t: r.top + scrollY, w: r.width, h: r.height, r: r.right + scrollX, id: e.getAttribute('data-testid') || '' } }), sel)
const sameRects = (a, b) => a.length === b.length && a.every((x, i) => ['l', 't', 'w', 'h'].every((k) => close(x[k], b[i][k], 0.5)))

// 中文断行扫描：末行 ≥ 2 个字；分词器给出的两字及以上词、不可拆词表里的词不跨行。
const scan = (page, rootSel, keep) => page.evaluate(({ rootSel, keep }) => {
  const bad = []
  const seg = new Intl.Segmenter('zh-Hans', { granularity: 'word' })
  const HAN = /\p{Script=Han}/u
  const blockOf = (n) => { let e = n.parentElement; while (e && /^inline/.test(getComputedStyle(e).display)) e = e.parentElement; return e }
  for (const root of document.querySelectorAll(rootSel)) {
    const blocks = new Map()
    const w = document.createTreeWalker(root, NodeFilter.SHOW_TEXT)
    for (let n = w.nextNode(); n; n = w.nextNode()) {
      const el = n.parentElement
      if (!n.textContent.trim() || !el || el.closest('script,style,[aria-hidden="true"]') || getComputedStyle(el).visibility === 'hidden') continue
      const b = blockOf(n)
      if (!blocks.has(b)) blocks.set(b, [])
      blocks.get(b).push(n)
    }
    for (const [b, nodes] of blocks) {
      const rg = document.createRange()
      const chars = []
      for (const n of nodes) for (let i = 0; i < n.textContent.length; i++) {
        rg.setStart(n, i); rg.setEnd(n, i + 1)
        const r = rg.getClientRects()[0]
        if (r && r.width > 0) chars.push({ ch: n.textContent[i], top: r.top })
      }
      if (chars.length < 2) continue
      const text = chars.map((c) => c.ch).join('')
      const lines = []
      chars.forEach((c, i) => { const L = lines[lines.length - 1]; if (!L || Math.abs(L.top - c.top) > 6) lines.push({ top: c.top, from: i, to: i }); else L.to = i })
      const label = (b.getAttribute('data-testid') || b.className || b.tagName).toString().slice(0, 40)
      if (lines.length >= 2) {
        const last = chars.slice(lines[lines.length - 1].from).map((c) => c.ch).join('').trim()
        if (last.length < 2) bad.push(`末行只剩「${last}」：${text.slice(0, 30)}（${label}）`)
      }
      const lineOf = (i) => lines.findIndex((L) => i >= L.from && i <= L.to)
      const keepSpans = []
      for (const k of keep) for (let at = text.indexOf(k); at >= 0; at = text.indexOf(k, at + 1)) keepSpans.push([at, at + k.length])
      for (const s of seg.segment(text)) {
        // 分词器可能把不可拆词的一部分和邻字连成别的词（「智能体会」→「体会」）；压在不可拆词上的词不单独查，由下面的词表检查管。
        if (keepSpans.some(([a, b]) => s.index < b && s.index + s.segment.length > a)) continue
        if (s.isWordLike && s.segment.length >= 2 && HAN.test(s.segment) && lineOf(s.index) !== lineOf(s.index + s.segment.length - 1)) bad.push(`词「${s.segment}」跨行：${text.slice(0, 30)}（${label}）`)
      }
      for (const k of keep) for (let at = text.indexOf(k); at >= 0; at = text.indexOf(k, at + 1)) if (lineOf(at) !== lineOf(at + k.length - 1)) bad.push(`不可拆词「${k}」跨行：${text.slice(0, 30)}（${label}）`)
    }
  }
  return bad
}, { rootSel, keep })
async function wrapCheck(page, rootSel, tag) {
  const bad = await scan(page, rootSel, KEEP)
  check(bad.length === 0, `${tag} V7 断行：${bad.slice(0, 5).join('；')}`)
}

// 区块内的行 / 组头 / 工具条 / 管理员行 / 翻页条：V5 的「提示不占位」只比这些的矩形。
const BLOCK_ITEMS = 'li.msp-row, li.msp-group, li.msp-pagerrow, [data-testid="mcp-toolbar"], [data-testid="mcp-admin-row"]'

for (const [name, vp] of [['宽', WIDE], ['窄', NARROW]]) {
  const page = await newPage(vp)
  const tag = `[${name} ${vp.width}×${vp.height}]`
  try {
    at(`${tag} 面板`)

    // —— V1 首屏（只量宽屏设置弹框）、V2 行高、V3 右缘、V4 点对齐 ——
    await open(page, urlOf(vp))
    if (vp === WIDE) {
      const f = await page.evaluate(() => {
        const h1 = document.querySelector('[data-testid="agent-access-tabs"]') // 页标题已去掉，页签条就是页面最上面一行
        let sc = h1.parentElement
        while (sc && !(['auto', 'scroll'].includes(getComputedStyle(sc).overflowY) && sc.scrollHeight > sc.clientHeight)) sc = sc.parentElement
        const area = sc ? sc.getBoundingClientRect() : { top: 0, bottom: innerHeight, height: innerHeight } // 找不到滚动层时按整页视口量
        const rows = [...document.querySelectorAll('li.msp-row')].map((e) => e.getBoundingClientRect()).filter((r) => r.top >= area.top - 0.5 && r.bottom <= area.bottom + 0.5)
        const span = rows.length ? Math.max(...rows.map((r) => r.bottom)) - Math.min(...rows.map((r) => r.top)) : 0
        return { gap: h1.getBoundingClientRect().top - area.top, rows: rows.length, share: span / area.height }
      })
      check(f.gap <= 24, `${tag} V1 页签条上方空白 ${f.gap} > 24`)
      check(f.rows >= 6, `${tag} V1 首屏完整可见的服务行 ${f.rows} < 6`)
      check(f.share >= 0.6, `${tag} V1 服务行区域只占内容区高度的 ${(f.share * 100).toFixed(0)}% < 60%`)
      await page.screenshot({ path: path.join(out, 'wide-first-screen.png') })
    }
    await open(page, urlOf(vp)) // 展开「用不了」：行高、右缘、点对齐要把它也量进去
    if (await page.locator('[data-testid="mcp-group-toggle"][aria-expanded="false"]').count()) await page.click('[data-testid="mcp-group-toggle"]')
    await settle(page)
    const rowFacts = await page.evaluate(() => [...document.querySelectorAll('li.msp-row')].map((li) => {
      const r = li.getBoundingClientRect()
      const sub = li.querySelector('[data-testid="mcp-sub"]')
      const name = li.querySelector('.msp-name').getBoundingClientRect()
      const dot = li.querySelector('.msp-dot').getBoundingClientRect()
      const act = li.querySelector('.msp-act').getBoundingClientRect()
      const more = li.querySelector('.msp-moreslot').getBoundingClientRect()
      const btn = li.querySelector('[data-testid="mcp-primary"]')?.getBoundingClientRect()
      return { id: li.getAttribute('data-testid'), h: r.height, subLines: sub ? Math.round(sub.getBoundingClientRect().height / 18) : 0, dotDy: Math.abs(dot.top + dot.height / 2 - (name.top + name.height / 2)), actR: act.right, moreR: more.right, btnH: btn ? btn.height : 0, btnR: btn ? btn.right : 0, btnDy: btn ? btn.top - r.top : 0, moreDy: more.top - r.top }
    }))
    check(rowFacts.length >= 20, `${tag} V2 示例行数只有 ${rowFacts.length}`)
    for (const f of rowFacts) {
      const want = f.subLines ? 55 + 18 * f.subLines : 53 // 无副行 53；一行 73，之后每多一行 +18
    check(close(f.h, want, 1), `${tag} V2 ${f.id} 行高 ${f.h}，应为 ${want}（副行 ${f.subLines} 行）`)
      check(!f.btnH || close(f.btnH, 32, 0.5), `${tag} V2 ${f.id} 主按钮高 ${f.btnH} ≠ 32`)
      check(close(f.dotDy, 0, 1.5), `${tag} V4 ${f.id} 状态点与名称行中心偏差 ${f.dotDy.toFixed(1)}`)
      check(close(f.actR, rowFacts[0].actR, 0.5) && close(f.moreR, rowFacts[0].moreR, 0.5) && (!f.btnR || close(f.btnR, f.actR, 0.5)), `${tag} V3 ${f.id} 右缘不齐：主动作槽 ${f.actR} / ⋯ 槽 ${f.moreR} / 按钮 ${f.btnR}（首行 ${rowFacts[0].actR} / ${rowFacts[0].moreR}）`)
      if (vp === NARROW) check(!f.btnH || (close(f.btnDy, 10, 1) && close(f.moreDy, 10, 1)), `${tag} V8 ${f.id} 主按钮 / ⋯ 不在第一行右侧（距行顶 ${f.btnDy} / ${f.moreDy}）`)
    }
    const heads = await page.evaluate(() => [...document.querySelectorAll('li.msp-group')].map((e) => e.getBoundingClientRect().height))
    check(heads.length === 3 && heads.every((h) => close(h, 32, 0.5)), `${tag} V2 组头高 ${heads}，应为 3 个 32`)
    const admin = await rects(page, '[data-testid="mcp-admin-row"]')
    check(admin.length === 1 && close(admin[0].h, 44 + 1, 1.5), `${tag} V2 管理员行高 ${admin[0]?.h}，应为 44（含上边线）`)

    at(`${tag} V5`)
    // —— V5 提示不占位：「⋯ → 刷新工具列表」出浮层前后，区块内各项矩形不变 ——
    const before = await rects(page, BLOCK_ITEMS)
    await page.click('[data-testid="mcp-row-svc_ready"] [data-testid="mcp-more"]')
    await page.click('[data-testid="mcp-menu-refresh"]')
    await page.waitForFunction(() => document.body.innerText.includes('已刷新'), null, { timeout: 5000 }).catch(() => undefined)
    const during = await rects(page, BLOCK_ITEMS)
    check(sameRects(before, during), `${tag} V5 浮层出现时区块内 ${before.length} 项里有位置或尺寸变了`)
    await page.waitForTimeout(600)
    check(sameRects(before, await rects(page, BLOCK_ITEMS)), `${tag} V5 刷新完成后区块内位置或尺寸变了`)

    at(`${tag} V7 弹框`)
    // —— V7 面板与各弹框的断行 ——
    await wrapCheck(page, '[data-testid="mcp-services-panel"]', `${tag} 面板`)
    for (const [id, label, ready] of [['svc_secret', '补密钥', 'mcp-field-client-secret'], ['svc_eg_hosts', '确认地址', 'mcp-egress-extra'], ['svc_eg_gone', '电脑已移除', 'mcp-field-egress']]) {
      await open(page, urlOf(vp))
      await page.click(`[data-testid="mcp-row-${id}"] [data-testid="mcp-primary"]`)
      await page.waitForSelector('[data-testid="mcp-service-dialog"]')
      await settle(page)
      const inView = await page.evaluate((t) => { const e = document.querySelector(`[data-testid="${t}"]`); const d = document.querySelector('[data-testid="mcp-service-dialog"]').getBoundingClientRect(); const r = e.getBoundingClientRect(); return { focus: document.activeElement === e || e.contains(document.activeElement), inside: r.top >= d.top - 1 && r.bottom <= d.bottom + 1 } }, ready)
      check(inView.focus && inView.inside, `${tag} V7 修改设置（${label}）焦点没落在 ${ready} 或它不在弹框可视区内：${JSON.stringify(inView)}`)
      await wrapCheck(page, '[data-testid="mcp-service-dialog"]', `${tag} 修改设置（${label}）`)
      await page.keyboard.press('Escape')
    }
    await open(page, urlOf(vp))
    await page.click('[data-testid="mcp-row-svc_unbound"] [data-testid="mcp-primary"]')
    await page.waitForSelector('[data-testid="mcp-bind-dialog"]')
    await settle(page)
    // —— V6 绑定弹框切分段高度不变 ——
    const h1 = (await rects(page, '[data-testid="mcp-bind-dialog"]'))[0].h
    await wrapCheck(page, '[data-testid="mcp-bind-dialog"]', `${tag} 绑定弹框（粘贴令牌）`)
    await page.click('[data-testid="mcp-bind-mode-vault"]')
    await page.waitForSelector('[data-testid="mcp-bind-creds"], [data-testid="mcp-bind-vault-empty"]')
    await settle(page)
    const h2 = (await rects(page, '[data-testid="mcp-bind-dialog"]'))[0].h
    check(close(h1, h2, 0.5), `${tag} V6 绑定弹框切分段后高度 ${h1} → ${h2}`)
    await wrapCheck(page, '[data-testid="mcp-bind-dialog"]', `${tag} 绑定弹框（从保险箱选择）`)
    await page.screenshot({ path: path.join(out, `${vp === WIDE ? 'wide' : 'narrow'}-bind.png`) })
    await page.keyboard.press('Escape')

    at(`${tag} V6 调用上限`)
    // —— V6 调用上限弹框：「上次修改」出现前后高度不变；V7 断行 ——
    await open(page, urlOf(vp, 'mcpLimitsStale=1'))
    await page.click('[data-testid="mcp-limits"]')
    await page.waitForSelector('[data-testid="mcp-limits-dialog"]')
    await settle(page)
    const l1 = await rects(page, '[data-testid="mcp-limits-dialog"], [data-testid="mcp-limits-dialog"] [data-testid^="mcp-limits-row-"]')
    await wrapCheck(page, '[data-testid="mcp-limits-dialog"]', `${tag} 调用上限弹框`)
    await page.fill('[data-testid="mcp-limits-input-userCallsPerMin"]', '40')
    await page.click('[data-testid="mcp-limits-save"]')
    await page.waitForFunction(() => document.querySelector('[data-testid="mcp-limits-by"]')?.textContent.trim().length > 0, null, { timeout: 5000 })
    const l2 = await rects(page, '[data-testid="mcp-limits-dialog"], [data-testid="mcp-limits-dialog"] [data-testid^="mcp-limits-row-"]')
    check(sameRects(l1, l2), `${tag} V6 调用上限弹框「上次修改」出现前后位置或尺寸变了`)
    await page.screenshot({ path: path.join(out, `${vp === WIDE ? 'wide' : 'narrow'}-limits.png`) })

    at(`${tag} V15 登记弹框`)
    // —— V15 登记弹框检查没过的各种情形（亮 / 暗）：检查前后，弹框总高度、地址 / 登录方式 / 证书三个说明位的位置与高度、弹框外各行都不变；说明不出现孤字与跨行词 ——
    const NOTES = '[data-testid="mcp-service-dialog"], [data-testid="mcp-err-endpoint"], [data-testid="mcp-err-auth"], [data-testid="mcp-err-trust"]'
    for (const scheme of ['light', 'dark']) {
      await page.emulateMedia({ colorScheme: scheme })
      await open(page, urlOf(vp))
      for (const [label, host, kind] of [['① 不是 MCP', 'plain'], ['② 连不上', 'down'], ['③ 自签证书', 'cert-self'], ['③ 名字对不上', 'cert-name'], ['③ 已过期', 'cert-expired'], ['④ 登录方式不符（带按钮）', 'authx', 'oauth'], ['④ 要明确选', 'pub'], ['内网地址层级', 'internal']]) {
        stage = `${tag} V15 ${scheme} ${label}`
        await page.click('[data-testid="mcp-add"]')
        await page.waitForSelector('[data-testid="mcp-service-dialog"]')
        await page.fill('[data-testid="mcp-field-display"]', '检查示例')
        await page.fill('[data-testid="mcp-field-endpoint"]', `https://${host}.example.test/mcp`)
        await page.fill('[data-testid="mcp-field-name"]', 'gatecheck')
        if (kind) { await page.click('[data-testid="mcp-field-auth"]'); await page.click(`[data-testid="mcp-field-auth-opt-${kind}"]`) }
        await page.click('details.msd-adv summary') // 先展开「高级」：证书说明位出错前后都在
        await settle(page)
        const [n0, o0] = [await rects(page, NOTES), await rects(page, BLOCK_ITEMS)]
        await page.click('[data-testid="mcp-check"]')
        await page.waitForFunction(() => document.querySelector('[data-testid="mcp-err-endpoint"].msd-bad, [data-testid="mcp-err-auth"].msd-bad'), null, { timeout: 5000 })
        await settle(page)
        const [n1, o1] = [await rects(page, NOTES), await rects(page, BLOCK_ITEMS)]
        check(n0.length === 4 && sameRects(n0, n1), `${tag} V15 ${scheme} ${label}：检查前后弹框或说明位的位置尺寸变了 ${JSON.stringify(n0.map((r) => [r.id, r.t, r.h]))} → ${JSON.stringify(n1.map((r) => [r.id, r.t, r.h]))}`)
        check(sameRects(o0, o1), `${tag} V15 ${scheme} ${label}：弹框外区块内 ${o0.length} 项里有位置或尺寸变了`)
        const seen = await page.evaluate(() => [document.activeElement?.getAttribute('data-testid'), document.querySelector('[data-testid="mcp-err-trust"]')?.textContent.startsWith('服务出示的证书'), !!document.querySelector('[data-testid="mcp-auth-switch"]')])
        if (host === 'cert-self') check(seen[0] === 'mcp-field-trust' && seen[1], `${tag} V15 ${scheme} ${label}：焦点没落到证书框或没写明服务出示的证书 ${JSON.stringify(seen)}`)
        if (host === 'authx') check(seen[2], `${tag} V15 ${scheme} ${label}：没有「改成…」按钮`)
        await wrapCheck(page, '[data-testid="mcp-service-dialog"]', `${tag} V15 ${scheme} ${label}`)
        if (host === 'cert-self' || host === 'authx') await page.screenshot({ path: path.join(out, `reg-${host}-${scheme}-${vp === WIDE ? 'wide' : 'narrow'}.png`) })
        await page.click('[data-testid="mcp-cancel"]')
      }
    }
    await page.close()
  } catch (e) {
    // CI 不留截图：带上 Playwright 的等待日志（卡在哪个元素、被谁挡住），不用重跑就能定位。
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n').slice(0, 14).map((l) => l.trim()).filter(Boolean).join(' ⏎ ')}`)
    await page.screenshot({ path: path.join(out, `error-${vp.width}-${checks}.png`) }).catch(() => undefined)
    await page.close().catch(() => undefined)
  }
}

at('V8')
// —— V8 窄屏打开设置弹框地址落到整页，参数保留 ——
try {
  const page = await newPage(NARROW)
  await page.goto(`${base}/actions?settings=agents&${mock('mcpMany=1&mcp=svc_eg_gone')}`, { waitUntil: 'load' })
  await page.waitForSelector('[data-testid="mcp-services-panel"]', { timeout: 60_000 })
  await settle(page)
  const f = await page.evaluate(() => ({ path: location.pathname, q: Object.fromEntries(new URLSearchParams(location.search)), sw: document.documentElement.scrollWidth, cw: document.documentElement.clientWidth, panel: document.querySelector('[data-testid="mcp-services-panel"]').getBoundingClientRect().width, detail: !!document.querySelector('[data-testid="mcp-row-svc_eg_gone"] [data-testid="mcp-detail"]') }))
  // `mcp` 参数处理完深链就从地址里清掉（和宽屏一致）；其余参数要保留，深链那一行要已展开。
  check(f.path === '/settings/agents' && f.q.mcpMany === '1' && f.detail, `[窄] V8 没有落到整页或参数丢了或深链行没展开：${f.path} ${JSON.stringify(f.q)} detail=${f.detail}`)
  check(f.sw <= f.cw, `[窄] V8 有横向滚动：scrollWidth ${f.sw} > clientWidth ${f.cw}`)
  await page.close()
} catch (e) { failures.push(`[窄] V8 脚本异常：${String(e.message).split('\n')[0]}`) }

at('V9')
// —— V9 非管理员 ——
try {
  const page = await newPage(WIDE)
  await open(page, urlOf(WIDE, 'mcpAdmin=off'))
  const f = await page.evaluate(() => ({ admin: document.querySelectorAll('[data-testid="mcp-admin-row"]').length, btns: document.querySelectorAll('.mcs-head button').length }))
  check(f.admin === 0 && f.btns === 1, `[宽] V9 非管理员：管理员行 ${f.admin} 个、区块头按钮 ${f.btns} 个`)
  await page.close()
} catch (e) { failures.push(`[宽] V9 脚本异常：${String(e.message).split('\n')[0]}`) }

at('V10')
// —— V10 七张 MCP 卡等高、无内部滚动、注意块在卡内可见；归属写「我的 / 团队 / 组织」 ——
for (const [name, vp] of [['宽', WIDE], ['窄', NARROW]]) {
  const page = await newPage(vp)
  const tag = `[${name} ${vp.width}×${vp.height}]`
  try {
    await page.goto(`${base}/actions?dialog=waiting&${mock('mockMcpCards=1')}`, { waitUntil: 'load' })
    await page.waitForSelector('[data-testid="decision-card"]', { timeout: 60_000 })
    await settle(page)
    // 卡堆里一次只渲染一张：从第一张翻到最后一张，只量 MCP 变更卡（卡高用 offsetHeight，不受缩放和动画中的变换影响）。
    const cards = []
    for (let i = 0; i < 14; i++) {
      const f = await page.evaluate(() => {
        const c = document.querySelector('[data-testid="decision-card"]')
        if (!c || c.getAttribute('data-kind') !== 'mcp_change') return null
        const body = c.querySelector('[data-testid="mcc-body"]')
        const attn = c.querySelector('[data-testid="mcd-attn"]')
        return { kind: c.querySelector('[data-testid="mcc-kind"]').textContent.trim(), h: c.offsetHeight, scroll: body.scrollHeight > body.clientHeight + 1, attnInBody: !attn || body.contains(attn), owner: c.querySelector('[data-testid="mcd-owner"]')?.textContent.trim() ?? '' }
      })
      if (f) {
        cards.push(f)
        const bad = await scan(page, '[data-testid="decision-card"]', KEEP)
        check(bad.length === 0, `${tag} V7 断行（待决卡 ${f.kind}）：${bad.slice(0, 5).join('；')}`)
      }
      // 直接在页面里点：翻页箭头可能被卡片外壳的浮层挡着，真点会等到超时。
      const went = await page.evaluate(() => {
        const b = [...document.querySelectorAll('button[aria-label="翻到下一张"]')].find((x) => x.offsetParent !== null)
        if (!b || b.disabled) return false
        b.click()
        return true
      })
      if (!went) break
      await page.waitForTimeout(900)
      await settle(page)
    }
    check(cards.length >= 7, `${tag} V10 只翻到 ${cards.length} 张 MCP 卡（应有 7 张）`)
    check(cards.every((c) => c.h === cards[0].h), `${tag} V10 MCP 卡高度不一：${cards.map((c) => c.h)}`)
    check(cards.every((c) => c.attnInBody), `${tag} V10 注意块不在卡正文里`)
    // 宽屏七张都不滚；窄屏登记卡内容比正文区高，正文内可滚（卡高固定，注意块在正文末尾），滚动情况记进 result.json 供评审。
    if (vp === WIDE) check(cards.every((c) => !c.scroll), `${tag} V10 有卡内部在滚动：${JSON.stringify(cards.map((c) => [c.kind, c.scroll]))}`)
    else cardScroll.push(...cards.map((c) => [c.kind, c.scroll]))
    check(cards.every((c) => ['', '我的', '团队', '组织'].includes(c.owner)), `${tag} V10 归属不是「我的 / 团队 / 组织」：${cards.map((c) => c.owner)}`)
    await page.screenshot({ path: path.join(out, `${vp === WIDE ? 'wide' : 'narrow'}-cards.png`) })
    await page.close()
  } catch (e) {
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n')[0]}`)
    await page.screenshot({ path: path.join(out, `error-${vp.width}-${checks}.png`) }).catch(() => undefined)
    await page.close().catch(() => undefined)
  }
}

at('V11')
// —— V11 分页与深链 ——
for (const [name, vp] of [['宽', WIDE], ['窄', NARROW]]) {
  const page = await newPage(vp)
  const tag = `[${name} ${vp.width}×${vp.height}]`
  try {
    await open(page, urlOf(vp, 'mcpMany=1'))
    const pageNo = () => page.evaluate(() => document.querySelector('[data-testid="cursor-page-no"]')?.textContent.trim() ?? '')
    const pageRows = () => page.evaluate(() => document.querySelectorAll('li.msp-row[data-cls="act"], li.msp-row[data-cls="ok"]').length)
    const toggle = page.locator('[data-testid="mcp-group-toggle"]')
    if ((await toggle.getAttribute('aria-expanded')) === 'true') await toggle.click()
    const a = [await pageNo(), await pageRows()]
    await toggle.click()
    await settle(page)
    const b = [await pageNo(), await pageRows()]
    await toggle.click()
    check(JSON.stringify(a) === JSON.stringify(b), `${tag} V11 展开「用不了」后页数或当前页变了：${a} → ${b}`)
    await page.click('[data-testid="cursor-page-next"]')
    await settle(page)
    const top = await page.evaluate(() => {
      const t = document.querySelector('[data-testid="mcp-toolbar"]') || document.querySelector('li.msp-group')
      let sc = t.parentElement
      while (sc && !(['auto', 'scroll'].includes(getComputedStyle(sc).overflowY) && sc.scrollHeight > sc.clientHeight)) sc = sc.parentElement
      return t.getBoundingClientRect().top - (sc ? sc.getBoundingClientRect().top : 0)
    })
    check(top >= 0 && top <= 80, `${tag} V11 翻页后列表开头距可视区顶 ${top}（应在 0–80）`)
    await page.close()
    for (const [id, q, bind] of [['svc_revoked', '', false], ['svc_ready', 'mcpMany=1', false], ['svc_org_dir', '', false], ['svc_unbound', '', true], ['svc_eg_gone', '', false]]) {
      const p = await newPage(vp)
      await p.goto(`${base}/actions?settings=agents&${mock(`${q}${q ? '&' : ''}mcp=${id}`)}`, { waitUntil: 'load' })
      await p.waitForSelector(`[data-testid="mcp-row-${id}"]`, { timeout: 60_000 })
      if (bind) await p.waitForSelector('[data-testid="mcp-bind-dialog"]')
      await p.waitForTimeout(600)
      await settle(p)
      const f = await p.evaluate((rid) => {
        const li = document.querySelector(`[data-testid="mcp-row-${rid}"]`)
        const r = li.getBoundingClientRect()
        let sc = li.parentElement
        while (sc && !(['auto', 'scroll'].includes(getComputedStyle(sc).overflowY) && sc.scrollHeight > sc.clientHeight)) sc = sc.parentElement
        const area = sc ? sc.getBoundingClientRect() : { top: 0, bottom: innerHeight }
        return { visible: r.top >= area.top - 1 && r.top < area.bottom - 20, detail: !!li.querySelector('[data-testid="mcp-detail"]'), edit: !!document.querySelector('[data-testid="mcp-service-dialog"]'), bind: !!document.querySelector('[data-testid="mcp-bind-dialog"]') }
      }, id)
      check(f.visible && f.detail && f.bind === bind && !f.edit, `${tag} V11 深链 ${id}：${JSON.stringify(f)}`)
      await p.close()
    }
  } catch (e) {
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n')[0]}`)
    await page.screenshot({ path: path.join(out, `error-${vp.width}-${checks}.png`) }).catch(() => undefined)
    await page.close().catch(() => undefined)
  }
}

at('V12')
// —— V12 页签「接入 / MCP 服务 / Skills」：一次只显示一个区块；不带参数默认落在「接入」；切换前后页签条的位置尺寸不变；?tab= 写进地址；刷新与深链后保持 ——
for (const [name, vp] of [['宽', WIDE], ['窄', NARROW]]) {
  const page = await newPage(vp)
  const tag = `[${name} ${vp.width}×${vp.height}]`
  try {
    const head = () => rects(page, '[data-testid="agent-access-tabs"], [data-testid="agent-access-tabs"] [role="tab"]')
    // 选中项字重变粗不改变页签宽度（按粗体预留）：页签条与每个页签的左沿、宽度、上沿、高度前后都相同。
    const stripSame = (x, y) => ['l', 't', 'w', 'h'].every((k) => close(x[k], y[k], 0.5))
    const sameHead = (x, y) => stripSame(x[0], y[0]) && x.slice(1).every((r, i) => ['l', 't', 'w', 'h'].every((k) => close(r[k], y[i + 1][k], 0.5)))
    const state = () => page.evaluate(() => ({ connect: !!document.querySelector('[data-testid="agent-auth"]'), mcp: !!document.querySelector('[data-testid="mcp-services-panel"]'), skill: !!document.querySelector('[data-testid="skill-panel"]'), tab: new URLSearchParams(location.search).get('tab'), sel: [...document.querySelectorAll('[data-testid="agent-access-tabs"] [role="tab"]')].map((e) => e.getAttribute('aria-selected')).join(), labels: [...document.querySelectorAll('[data-testid="agent-access-tabs"] [role="tab"]')].map((e) => e.textContent.trim()).join() }))
    const route = vp === WIDE ? '/actions?settings=agents' : '/settings/agents'
    const sep = vp === WIDE ? '&' : '?'
    await open(page, `${base}${route}${sep}${mockBare()}`, '[data-testid="agent-auth"]')
    const a = await head()
    check(a.length === 4, `${tag} V12 页签条 / 三个页签没找全：${a.length}`)
    const noTitle = await page.evaluate(() => !document.querySelector('.agent-access h1') && document.querySelector('[data-testid="agent-access-tabs"] [role="tablist"]')?.getAttribute('aria-label') === 'MCP / Skills')
    check(noTitle, `${tag} V12 页面里不该再有可见的页标题 h1，页签条要带无障碍名称 MCP / Skills`)
    const st0 = await state()
    check(st0.connect && !st0.mcp && !st0.skill && st0.sel === 'true,false,false' && st0.labels === '接入,MCP 服务,Skills', `${tag} V12 不带参数应落在「接入」，页签顺序接入 / MCP 服务 / Skills：${JSON.stringify(st0)}`)
    const goTab = async (n, ready, want, label) => {
      await page.click(`[data-testid="agent-access-tabs"] [role="tab"] >> nth=${n}`)
      await page.waitForSelector(ready, { timeout: 10_000 })
      await page.waitForTimeout(400)
      await settle(page)
      const st = await state()
      check(st.tab === want.tab && st.sel === want.sel && st.connect === want.connect && st.mcp === want.mcp && st.skill === want.skill, `${tag} V12 切到${label}后状态不对：${JSON.stringify(st)}`)
      const b = await head()
      check(sameHead(a, b), `${tag} V12 切到${label}后页签条的位置尺寸变了：${JSON.stringify(a.map((r) => [r.l, r.t, r.w, r.h]))} → ${JSON.stringify(b.map((r) => [r.l, r.t, r.w, r.h]))}`)
    }
    await goTab(1, '[data-testid="mcp-services-panel"]', { tab: 'mcp', sel: 'false,true,false', connect: false, mcp: true, skill: false }, 'MCP 服务')
    await goTab(2, '[data-testid="skill-panel"]', { tab: 'skills', sel: 'false,false,true', connect: false, mcp: false, skill: true }, 'Skills')
    await page.screenshot({ path: path.join(out, `${vp === WIDE ? 'wide' : 'narrow'}-tab-skills.png`) })
    await goTab(0, '[data-testid="agent-auth"]', { tab: 'connect', sel: 'true,false,false', connect: true, mcp: false, skill: false }, '接入')
    await page.screenshot({ path: path.join(out, `${vp === WIDE ? 'wide' : 'narrow'}-tab-connect.png`) })
    // 带 ?tab= 的地址直接落在对应页签（宽屏经设置弹框、窄屏整页）；窄屏再刷新一次仍在。
    for (const [t, want] of [['skills', { skill: true, sel: 'false,false,true' }], ['connect', { connect: true, sel: 'true,false,false' }], ['mcp', { mcp: true, sel: 'false,true,false' }]]) {
      await page.goto(`${base}${route}${sep}tab=${t}&${mockBare()}`, { waitUntil: 'load' })
      await page.waitForSelector('[data-testid="agent-access-tabs"]', { timeout: 60_000 })
      await settle(page)
      const st = await state()
      check(st.sel === want.sel && !!st.skill === !!want.skill && !!st.connect === !!want.connect && !!st.mcp === !!want.mcp, `${tag} V12 带 ?tab=${t} 的地址没有落在对应页签：${JSON.stringify(st)}`)
      if (vp === NARROW) {
        await page.reload({ waitUntil: 'load' })
        await page.waitForSelector('[data-testid="agent-access-tabs"]', { timeout: 60_000 })
        await settle(page)
        const st3 = await state()
        check(st3.sel === want.sel && st3.tab === t, `${tag} V12 刷新后没有停在 ${t}：${JSON.stringify(st3)}`)
      }
    }
    // 深链 ?mcp=<id> 一律落在 MCP 服务，不管 ?tab= 写什么。
    await page.goto(`${base}${route}${sep}tab=skills&${mockBare('mcp=svc_unbound')}`, { waitUntil: 'load' })
    await page.waitForSelector('[data-testid="agent-access-tabs"]', { timeout: 60_000 })
    await page.waitForSelector('[data-testid="mcp-bind-dialog"]', { timeout: 20_000 })
    const st4 = await state()
    check(st4.mcp && !st4.skill && !st4.connect && st4.sel === 'false,true,false', `${tag} V12 深链 ?mcp= 没有落在 MCP 服务：${JSON.stringify(st4)}`)
    await page.close()
  } catch (e) {
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n')[0]}`)
    await page.screenshot({ path: path.join(out, `error-v12-${vp.width}.png`) }).catch(() => undefined)
    await page.close().catch(() => undefined)
  }
}

at('V14')
// —— V14 版面与设置里「守则」页同一套：三个页签的页签条、说明句头部、列表卡片的左右缘与「守则」页内容区的左右缘相等 ——
// 宽屏同在设置弹框里，直接比绝对坐标；窄屏「MCP / Skills」走整页，比相对各自容器可用宽度（不含滚动条）的左右内缩。
for (const [name, vp] of [['宽', WIDE], ['窄', NARROW]]) {
  const page = await newPage(vp)
  const tag = `[${name} ${vp.width}×${vp.height}]`
  try {
    const edges = (sel, contSel) => page.evaluate(({ sel, contSel }) => {
      const e = document.querySelector(sel)
      if (!e) return null
      const c = contSel ? document.querySelector(contSel) : document.documentElement
      const r = e.getBoundingClientRect()
      const cl = contSel ? c.getBoundingClientRect().left : 0
      return { l: r.left - cl, r: cl + c.clientWidth - r.right, w: r.width }
    }, { sel, contSel })
    await page.goto(`${base}/actions?settings=rules&${mockBare()}`, { waitUntil: 'load' })
    await page.waitForSelector('[data-testid="rules-list"]', { timeout: 60_000 })
    await settle(page)
    const ref = await edges('[data-testid="settings-rules"]', '.sd-pane')
    const refCard = await edges('[data-testid="rules-list"]', '.sd-pane')
    check(!!ref && !!refCard, `${tag} V14 没找到「守则」页内容区`)
    const route = vp === WIDE ? '/actions?settings=agents' : '/settings/agents'
    const sep = vp === WIDE ? '&' : '?'
    const cont = vp === WIDE ? '.sd-pane' : ''
    const same = (x, y, what) => check(!!x && !!y && close(x.l, y.l, 0.6) && close(x.r, y.r, 0.6), `${tag} V14 ${what} 左右缘与「守则」页不同：${JSON.stringify(x)} vs ${JSON.stringify(y)}`)
    for (const [t, headSel, cardSel, ready] of [['connect', '[data-testid="agent-auth"] .mcs-head', '[data-testid="agent-list"]', '[data-testid="agent-auth"]'], ['mcp', '[data-testid="mcp-services-panel"] .mcs-head', '[data-testid="mcp-list"]', '[data-testid="mcp-services-panel"]'], ['skills', '[data-testid="skill-panel"] .mcs-head', '[data-testid="skill-list"]', '[data-testid="skill-panel"]']]) {
      await page.goto(`${base}${route}${sep}tab=${t}&${mockBare(t === 'connect' ? 'state=filled' : '')}`, { waitUntil: 'load' })
      await page.waitForSelector(ready, { timeout: 60_000 })
      await settle(page)
      const strip = await edges('[data-testid="agent-access-tabs"] [role="tablist"]', cont)
      check(!!strip && close(strip.l, ref.l, 0.6), `${tag} V14 ${t} 页签条左缘与「守则」页内容区不同：${strip?.l} vs ${ref.l}`)
      same(await edges(headSel, cont), ref, `${t} 页签的说明句头部`)
      const card = await edges(cardSel, cont)
      same(card, refCard, `${t} 页签的列表卡片`)
      if (t === 'connect') {
        const inv = await edges('[data-testid="agent-invite"]', cont)
        same(inv, ref, '接入页签的复制框一行')
        const emp = await edges('[data-testid="agent-list"]', cont)
        same(emp, refCard, '接入页签已接入列表卡片')
      }
      const btn = await page.evaluate((h) => { const b = document.querySelector(`${h} .mcs-primary`); const hd = document.querySelector(h); return b && hd ? hd.getBoundingClientRect().right - b.getBoundingClientRect().right : null }, headSel)
      check(btn !== null && btn >= -0.5 && btn <= 0.5, `${tag} V14 ${t} 页签的主按钮右缘没有贴齐头部右缘：${btn}`)
    }
    // 三个页签的主按钮（登记服务 / 新建 Skill / 手工创建）是同一款：同高、同底色、同圆角、同字号。
    const looks = []
    for (const [t, sel] of [['mcp', '[data-testid="mcp-add"]'], ['skills', '[data-testid="skill-add"]'], ['connect', '[data-testid="agent-create"]']]) {
      await page.goto(`${base}${route}${sep}tab=${t}&${mockBare()}`, { waitUntil: 'load' })
      await page.waitForSelector(sel, { timeout: 60_000 })
      await settle(page)
      looks.push(await page.evaluate((s) => { const e = document.querySelector(s); const c = getComputedStyle(e); return [Math.round(e.getBoundingClientRect().height), c.backgroundColor, c.borderRadius, c.fontSize, c.color].join('|') }, sel))
    }
    check(new Set(looks).size === 1, `${tag} V14 三个页签的主按钮样式不一致：${JSON.stringify(looks)}`)
    await page.close()
  } catch (e) {
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n')[0]}`)
    await page.screenshot({ path: path.join(out, `error-v14-${vp.width}.png`) }).catch(() => undefined)
    await page.close().catch(() => undefined)
  }
}

at('V13')
// —— V13 Skills 页签与 MCP 服务页签同一版式；「让你的 AI 自己接入」只在「接入」页签，版式与另两个一致 ——
// Skills：不套外框；说明句 + 「新建 Skill」在页签下一行，与 MCP 页签的「登记服务」同一高度、同一右缘；行内按钮 32 高，⋯ 槽 32，逐行右缘相等。
// 接入页签：页签下一行说明句，不重复小标题、没有分隔线；输入框与按钮 32 高；MCP / Skills 页签下没有这块。
for (const [name, vp] of [['宽', WIDE], ['窄', NARROW]]) {
  const page = await newPage(vp)
  const tag = `[${name} ${vp.width}×${vp.height}]`
  try {
    const route = vp === WIDE ? '/actions?settings=agents&' : '/settings/agents?'
    const rect = (sel) => page.evaluate((s) => { const e = document.querySelector(s); if (!e) return null; const r = e.getBoundingClientRect(); return { l: r.left, t: r.top, r: r.right, b: r.bottom, w: r.width, h: r.height } }, sel)
    const agentBlock = () => page.evaluate(() => {
      const a = document.querySelector('[data-testid="agent-auth"]')
      if (!a) return null
      const d = a.querySelector('.mcs-desc')
      const ctl = [...a.querySelectorAll('.mcs-head button, :scope > .invite input, :scope > .invite button')].map((e) => e.getBoundingClientRect().height)
      return { borderTop: getComputedStyle(a).borderTopWidth, h2: a.querySelectorAll('h2').length, ctl, descTop: d ? d.getBoundingClientRect().top : -1, descFont: d ? parseFloat(getComputedStyle(d).fontSize) : 0 }
    })
    await page.goto(`${base}${route}${mock()}`, { waitUntil: 'load' })
    await page.waitForSelector('[data-testid="mcp-services-panel"]', { timeout: 60_000 })
    await settle(page)
    const tabsB = (await rect('[data-testid="agent-access-tabs"]')).b
    const mcpAdd = await rect('[data-testid="mcp-add"]')
    const ab1 = await agentBlock()
    await page.click('[data-testid="agent-access-tabs"] [role="tab"] >> nth=2')
    await page.waitForSelector('[data-testid="skill-panel"]', { timeout: 10_000 })
    await page.waitForSelector('li[data-testid^="skill-row-"]', { timeout: 10_000 })
    await settle(page)
    const sp = await page.evaluate(() => { const e = document.querySelector('[data-testid="skill-panel"]'); const cs = getComputedStyle(e); return { border: cs.borderTopWidth, padL: cs.paddingLeft } })
    check(sp.border === '0px' && sp.padL === '0px', `${tag} V13 Skill 块还套着外框或内边距：${JSON.stringify(sp)}`)
    const add = await rect('[data-testid="skill-add"]')
    check(add && close(add.h, 32, 0.5), `${tag} V13 「新建 Skill」高 ${add?.h}，应为 32`)
    // 窄屏两个页签的说明句折行、按钮落点本来就不同，位置、行高与状态标签对齐只在宽屏比。
    if (vp === WIDE) check(add && close(add.t - tabsB, mcpAdd.t - tabsB, 0.5) && close(add.r, mcpAdd.r, 0.5), `${tag} V13 「新建 Skill」与「登记服务」的位置不一致：相对页签下沿 ${add && add.t - tabsB} / ${mcpAdd.t - tabsB}，右缘 ${add?.r} / ${mcpAdd.r}`)
    const rows = await page.evaluate(() => [...document.querySelectorAll('li[data-testid^="skill-row-"]')].map((li) => {
      const g = li.querySelector('[data-testid="skill-guide"]').getBoundingClientRect()
      const m = li.querySelector('[data-testid="skill-more"]')?.getBoundingClientRect()
      const p = li.querySelector('[data-testid="skill-pill"]').getBoundingClientRect()
      return { h: li.getBoundingClientRect().height, sub: !!li.querySelector('.skp-sub'), gh: g.height, gr: g.right, mh: m ? m.height : 0, mw: m ? m.width : 0, mr: m ? m.right : 0, pr: p.right, lr: li.getBoundingClientRect().right }
    }))
    check(rows.length >= 2, `${tag} V13 示例 Skill 行只有 ${rows.length} 行`)
    for (const [i, r] of rows.entries()) {
      check(close(r.gh, 32, 0.5), `${tag} V13 第 ${i + 1} 行「使用说明」高 ${r.gh}，应为 32`)
      check(!r.mh || (close(r.mh, 32, 0.5) && close(r.mw, 32, 0.5) && close(r.mr, r.lr - 10, 0.5)), `${tag} V13 第 ${i + 1} 行「⋯」不是 32×32 贴行内右缘（行右缘 − 10 内边距）：${r.mw}×${r.mh} 右缘 ${r.mr} / 行右缘 ${r.lr}`)
      if (vp === WIDE) check(close(r.gr, rows[0].gr, 0.5) && close(r.pr, rows[0].pr, 0.5), `${tag} V13 第 ${i + 1} 行按钮或状态标签右缘与首行不齐：${r.gr}/${r.pr} vs ${rows[0].gr}/${rows[0].pr}`)
      if (!r.sub && vp === WIDE) check(close(r.h, 73, 1), `${tag} V13 第 ${i + 1} 行高 ${r.h}，与 MCP 行（一行副行 73）不一致`)
    }
    const ov = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
    check(ov <= 0, `${tag} V13 Skills 页签横向溢出 ${ov}px`)
    const ab2 = await agentBlock()
    check(ab1 === null && ab2 === null, `${tag} V13 「让你的 AI 自己接入」不该出现在 MCP 服务 / Skills 页签下`)
    await page.screenshot({ path: path.join(out, `${vp === WIDE ? 'wide' : 'narrow'}-skills-layout.png`) })
    // 「接入」页签：与另两个同一版式——页签下一行说明句，不重复小标题，没有分隔线；输入框与按钮 32 高。
    await page.click('[data-testid="agent-access-tabs"] [role="tab"] >> nth=0')
    await page.waitForSelector('[data-testid="agent-auth"]', { timeout: 10_000 })
    await settle(page)
    const ab3 = await agentBlock()
    check(!!ab3, `${tag} V13 接入页签下没有接入区块`)
    if (ab3) {
      const emptyIn = await page.evaluate(() => { const e = document.querySelector('[data-testid="agent-empty"]'); return !!e && getComputedStyle(e).borderTopWidth === '1px' })
      check(emptyIn, `${tag} V13 接入页签的空态没有放进带边框的卡片`)
      check(ab3.h2 === 0, `${tag} V13 接入页签下重复写了小标题（${ab3.h2} 个）`)
      check(ab3.borderTop === '0px', `${tag} V13 接入区块顶上还有分隔线：${ab3.borderTop}`)
      check(ab3.ctl.length >= 3 && ab3.ctl.every((h) => close(h, 32, 0.5)), `${tag} V13 接入页签的输入框 / 按钮不是 32 高：${ab3.ctl}`)
      check(close(ab3.descFont, 13, 0.01) && ab3.descTop - tabsB >= 0 && ab3.descTop - tabsB <= 24, `${tag} V13 接入页签的说明句应紧跟页签（字号 ${ab3.descFont}，距页签下沿 ${ab3.descTop - tabsB}）`)
    }
    const ov3 = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
    check(ov3 <= 0, `${tag} V13 接入页签横向溢出 ${ov3}px`)
    await page.screenshot({ path: path.join(out, `${vp === WIDE ? 'wide' : 'narrow'}-skills-layout.png`) })
    await page.close()
  } catch (e) {
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n')[0]}`)
    await page.screenshot({ path: path.join(out, `error-v13-${vp.width}.png`) }).catch(() => undefined)
    await page.close().catch(() => undefined)
  }
}

clearTimeout(watchdog)
await browser.close()
await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures, narrowCardScroll: cardScroll }, null, 2))
console.log(`几何门：${checks} 条断言，${failures.length} 条失败`)
failures.slice(0, 60).forEach((f) => console.log(`  ✗ ${f}`))
process.exit(failures.length ? 1 : 0)
