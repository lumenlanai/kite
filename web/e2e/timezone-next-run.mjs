// 改账号时区后，定时自动按新时区的当地时刻运行（真浏览器 + 真服务端，不用示例数据）。
// 服务端时区固定为 UTC、浏览器在洛杉矶。环境变量：RELAY_BIN、LIVE_BASE_URL（生产构建的预览，接口代理到 8789）、PLAYWRIGHT_CORE_MODULE、GATE_OUT。
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import path from 'node:path'
const out = path.resolve(process.env.GATE_OUT || 'timezone-next-run')
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const RELAY = '127.0.0.1:8789'
const LA = 'America/Los_Angeles'
const [machineToken, password] = [crypto.randomUUID(), crypto.randomUUID()]
const relay = spawn(process.env.RELAY_BIN, { stdio: ['ignore', 'pipe', 'pipe'], env: { PATH: process.env.PATH, HOME: path.dirname(process.env.RELAY_BIN), TZ: 'UTC', KITE_RELAY_ADDR: RELAY, KITE_RELAY_DEV_ALLOW_ANY_ORIGIN: 'true', KITE_RELAY_BOOTSTRAP_TOKEN: machineToken, KITE_RELAY_BOOTSTRAP_MACHINE: 'm1' } })
let log = ''
for (const s of [relay.stdout, relay.stderr]) s.on('data', (d) => { log += d })
async function until(what, probe) {
  for (let i = 0; i < 120; i++) {
    const got = await Promise.resolve().then(probe).catch(() => null)
    if (got) return got
    await new Promise((r) => setTimeout(r, 250))
  }
  throw new Error(`等不到：${what}`)
}
let bearer = ''
async function api(method, url, body) {
  const res = await fetch(`http://${RELAY}${url}`, { method, headers: { 'Content-Type': 'application/json', ...(bearer && { Authorization: `Bearer ${bearer}` }) }, body: body && JSON.stringify(body) })
  assert.ok(res.ok, `${method} ${url} ${res.status}`)
  return res.json()
}
const clock = (iso, timeZone) => new Intl.DateTimeFormat('en-GB', { timeZone, hour: '2-digit', minute: '2-digit' }).format(new Date(iso))
let browser, page
try {
  await until('服务端启动', () => api('GET', '/solo-auth/status'))
  bearer = (await api('POST', '/solo-auth/setup', { code: /setup code: (\w+)/.exec(log)[1], password })).accessToken
  // 自动要挂在一台电脑上：按正式握手接入，报一家能跑自动的智能体。
  const machine = new WebSocket(`ws://${RELAY}/v1/daemon/connect`, { headers: { Authorization: `Bearer ${machineToken}` } })
  machine.onopen = () => machine.send(JSON.stringify({ type: 'hello', payload: { machineId: 'm1', hostname: 'PC-A', os: 'linux', version: '0.49.18', hasRunningSessions: true, agents: [{ name: 'claude', vendor: 'claude-code', installed: true, caps: { automation: { carrier: 'oneshot', files: 'readOnly', cost: true } } }] } }))
  await until('电脑接入', async () => (await api('GET', '/v1/bots/options')).machines?.[0]?.agents.length)
  const bot = await api('POST', '/v1/bots', { name: '晨报', brief: '写一份晨报。', triggers: [{ kind: 'daily', time: '09:00' }], machineId: 'm1', agent: 'claude', workdir: '~', deliver: { notify: true } })
  assert.equal(clock(bot.nextAt, 'UTC'), '09:00')
  browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true })
  page = await browser.newPage({ viewport: { width: 1440, height: 900 }, locale: 'zh-CN', timezoneId: LA })
  await page.addInitScript((wsBase) => { window.__KITE_RUNTIME__ = { wsBase } }, `ws://${RELAY}/v1/web/connect`)
  for (const first of [page.getByTestId('uimode-pick-easy'), page.locator('.tut-skip')]) await page.addLocatorHandler(first, () => first.click())
  await page.goto(new URL('/automations', process.env.LIVE_BASE_URL).href)
  await page.getByTestId('solo-login-password').fill(password)
  await page.getByTestId('solo-login-submit').click()
  await page.getByTestId('bots-new').click()
  await page.getByTestId('timezone-mismatch').waitFor()
  assert.equal((await api('GET', '/v1/account/timezone')).set, false, '有已开启的定时自动，却静默记下了时区')
  const layout = () => page.locator('.bf-sec, .bf-row, .bf-trig, .bf-tz').evaluateAll((els) => els.map((e) => { const { x, y, width, height } = e.getBoundingClientRect(); return [x, y, width, height] }))
  await page.waitForTimeout(300)
  const withTip = await layout()
  await page.getByTestId('timezone-mismatch-change').click()
  await page.getByTestId('timezone-mismatch').waitFor({ state: 'hidden' })
  assert.deepEqual(await layout(), withTip, '提示收起前后布局变了')
  assert.match(await page.getByTestId('timezone-effect').locator('li').innerText(), /晨报[^]*09:00$/)
  await page.getByTestId('timezone-save').click()
  await page.getByText('，1 个自动已重新安排').waitFor()
  await page.keyboard.press('Escape')
  await until('列表显示当地 09:00', async () => /(^|\s)09:00$/.test(await page.getByTestId(`bots-row-${bot.botId}`).locator('.bt-num').first().innerText()))
  const { nextAt } = await api('GET', `/v1/bots/${bot.botId}`)
  assert.equal(clock(nextAt, LA), '09:00')
  console.log('ok: 改成洛杉矶后，每天 09:00 的自动按当地 09:00 运行', bot.nextAt, '→', nextAt)
} finally {
  await page?.screenshot({ path: path.join(out, 'last.png') }).catch(() => {})
  if (!page || process.env.DEBUG) console.error(log.replace(/^.*(setup code|设置码).*$/gm, '').slice(-3000))
  await browser?.close()
  relay.kill()
}
