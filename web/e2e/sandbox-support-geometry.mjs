// 机器设置「默认审批」沙箱支持几何门：真浏览器里，同一台电脑依次切到 各状态（不需要 / 建议开启 / 已开启 / 需要重新开启 / 没起作用 / 正在处理）
// 与 通道用不了的各种情形（旧版云鸢 / 不能远程用 / 模板不在清单 / 电脑离线 / 另一项操作没结束），并在能浮出说明的状态下悬停：
// 「默认审批」各行的行高、行内各节点（名字、下拉、操作位）的位置，下拉的 x 与宽度，在所有情形下相同；悬停浮层出现前后版面不变。
// 1440 / 390 两种宽度 × 浅 / 深 × 中 / 英。在 dev mock 页上运行：BASE_URL、PLAYWRIGHT_CORE_MODULE、CHROME_BIN、GATE_OUT。
// 有断言失败时退出码为 1；测量结果写进 GATE_OUT/assertions.json，截图同目录。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5761'
const out = path.resolve(process.env.GATE_OUT || 'sandbox-support-gate')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true })
const failures = []
const check = (ok, msg) => { if (!ok) failures.push(msg) }

const VIEWPORTS = [{ width: 1440, height: 900 }, { width: 390, height: 844 }]
const THEMES = ['light', 'dark']
const LANGS = [{ name: 'zh', locale: 'zh-CN' }, { name: 'en', locale: 'en-US' }]

const tpl = (name) => ({ name, summary: { zh: '', en: '' }, params: [{ name: 'agent', values: ['antigravity'] }] })
const OK = { available: true, templates: [tpl('sandbox_userns_enable'), tpl('sandbox_userns_disable')] }
const active = (template) => ({ runId: 'adm_gate', template, args: template.startsWith('sandbox') ? { agent: 'antigravity' } : undefined, state: 'running' })
// hover=true：这一态能浮出说明（置灰时说原因，能点时说用途），悬停前后各量一次。
const STATES = [
  { name: 'none', sandbox: null },
  { name: 'suggested', sandbox: 'suggested', hover: true },
  { name: 'enabled', sandbox: 'enabled' },
  { name: 'stale', sandbox: 'stale', hover: true },
  { name: 'failed', sandbox: 'failed' },
  { name: 'busy', sandbox: 'suggested', adminRunActive: active('sandbox_userns_enable') },
  { name: 'legacy', sandbox: 'suggested', adminRun: null, hover: true },
  { name: 'extra-auth', sandbox: 'suggested', adminRun: { available: false, reason: 'extra_auth', templates: [] }, hover: true },
  { name: 'no-template', sandbox: 'enabled', adminRun: { available: true, templates: [tpl('sandbox_userns_enable')] }, hover: true },
  { name: 'offline', sandbox: 'suggested', online: false, hover: true },
  { name: 'other-busy', sandbox: 'stale', adminRunActive: active('diag_whoami'), hover: true },
]

// 把 mock 里的 PC-A 改成要量的那一态：智能体行里多一家 Antigravity（沙箱状态可空）与通道现状。改的是机群仓库里的这台电脑，弹框读的就是它。
const patch = (page, st) => page.evaluate((s) => {
  const fleet = document.getElementById('app').__vue_app__.config.globalProperties.$pinia.state.value.fleet
  fleet.machines = fleet.machines.map((m) => {
    if (![m.displayName, m.hostname, m.id].includes('PC-A')) return m
    const base = m.agents.find((a) => a.name === 'claude')
    const agy = { ...base, name: 'agy', vendor: 'antigravity', installed: true, sandbox: s.sandbox ? { state: s.sandbox } : undefined }
    const next = { ...m, online: s.online ?? true, agents: [...m.agents.filter((a) => a.name !== 'agy'), agy], adminRun: s.adminRun === undefined ? s.tplOk : s.adminRun ?? undefined, adminRunActive: s.adminRunActive }
    next.supportedAgents = [...(m.supportedAgents ?? []).filter((a) => a.name !== 'agy'), { name: 'agy', vendor: 'antigravity', display: 'Antigravity', installed: true }]
    return next
  })
}, { ...st, tplOk: OK })

const measure = (page) => page.evaluate(() => {
  const box = (e) => { if (!e) return null; const b = e.getBoundingClientRect(); return { l: +b.left.toFixed(1), t: +b.top.toFixed(1), w: +b.width.toFixed(1), h: +b.height.toFixed(1) } }
  const rows = [...document.querySelectorAll('.sc-perm')].map((r) => ({
    row: box(r), name: box(r.querySelector('.sc-perm-name')), sel: box(r.querySelector('.sc-perm-sel')), extra: box(r.querySelector('.sc-perm-extra')),
    kids: r.children.length, btnOverflow: (() => { const b = r.querySelector('.sc-sandbox'); return b ? b.getBoundingClientRect().right - r.querySelector('.sc-perm-extra').getBoundingClientRect().right : 0 })(),
  }))
  return { rows, docOverflow: document.documentElement.scrollWidth - window.innerWidth, tip: !!document.querySelector('[data-testid="sandbox-tip"]') }
})
const geometry = (m) => JSON.stringify(m.rows.map((r) => [r.row, r.name, r.sel, r.extra, r.kids]))

try {
  for (const viewport of VIEWPORTS) for (const theme of THEMES) for (const lang of LANGS) {
    const label = `${viewport.width}-${theme}-${lang.name}`
    const ctx = await browser.newContext({ viewport, locale: lang.locale, colorScheme: theme })
    const page = await ctx.newPage()
    try {
      await ctx.addInitScript(([t, l]) => { try { localStorage.setItem('kite.theme', t); localStorage.setItem('kite.lang', l) } catch { /* 无存储时按浏览器设置 */ } }, [theme, lang.name])
      const url = new URL('/devices', origin)
      url.search = new URLSearchParams({ mock: '1' })
      await page.goto(url.href)
      await page.getByTestId('dev-pc').filter({ has: page.locator('.dv-id b', { hasText: /^PC-A$/ }) }).click({ timeout: 30000 })
      await page.waitForTimeout(1500)
      await patch(page, STATES[1])
      await page.getByTestId('dev-settings').click()
      await page.locator('.ms-nav-item[data-section="permissions"]').click()
      await page.getByTestId('sandbox-agy').waitFor({ timeout: 10000 })
      await page.evaluate(() => document.fonts.ready)

      let base = null
      for (const st of STATES) {
        await patch(page, st)
        await page.waitForTimeout(350)
        const m = await measure(page)
        const present = await page.getByTestId('sandbox-agy').count()
        check(m.rows.length >= 2, `${label} ${st.name}: 默认审批的行数不对 ${m.rows.length}`)
        check(st.sandbox ? present === 1 : present === 0, `${label} ${st.name}: 操作按钮${st.sandbox ? '不见了' : '不该出现'}`)
        check(m.docOverflow <= 1, `${label} ${st.name}: 页面横向溢出 ${m.docOverflow}`)
        check(m.rows.every((r) => r.btnOverflow <= 1), `${label} ${st.name}: 按钮超出操作位`)
        base ??= m
        check(geometry(m) === geometry(base), `${label} ${st.name}: 行高 / 下拉 / 操作位的位置或大小变了 ${geometry(base)} → ${geometry(m)}`)
        await page.screenshot({ path: path.join(out, `${label}-${st.name}.png`) })
        if (!st.hover) continue
        await page.getByTestId('sandbox-agy').hover()
        await page.waitForTimeout(350)
        const over = await measure(page)
        check(over.tip, `${label} ${st.name}: 悬停没有浮出说明`)
        check(geometry(over) === geometry(m), `${label} ${st.name}: 悬停浮层出现后版面变了`)
        await page.screenshot({ path: path.join(out, `${label}-${st.name}-hover.png`) })
        await page.mouse.move(2, 2)
        await page.waitForTimeout(350)
        const after = await measure(page)
        check(!after.tip && geometry(after) === geometry(m), `${label} ${st.name}: 悬停浮层收起后版面没有回到原样`)
      }
    } catch (error) {
      failures.push(`${label}: ${error.message}`)
    } finally {
      await ctx.close()
    }
  }
} finally {
  await browser.close()
  await writeFile(path.join(out, 'assertions.json'), `${JSON.stringify({ passed: failures.length === 0, failures }, null, 2)}\n`)
  console.log(JSON.stringify({ passed: failures.length === 0, failures }, null, 2))
  if (failures.length) process.exitCode = 1
}
