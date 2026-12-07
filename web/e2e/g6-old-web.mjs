import assert from 'node:assert/strict'
import { readFile, mkdir } from 'node:fs/promises'
import { appendFileSync } from 'node:fs'

const diagnostics = process.env.G6_DIAGNOSTICS_DIR
if (diagnostics) await mkdir(diagnostics, { recursive: true })
const log = (file, line) => { if (diagnostics) appendFileSync(`${diagnostics}/${file}`, line + '\n') }
// Console output is untrusted. Suppress long opaque strings and URL queries.
const safe = text => text.replace(/https?:\/\/[^\s]+/g, '[url]').replace(/[A-Za-z0-9_\-]{16,}/g, '[redacted]').slice(0, 1000)

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE)
const origin = (await readFile(process.env.G6_ADDRESS_FILE, 'utf8')).trim()
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN || '/usr/bin/google-chrome', headless: true, args: ['--no-sandbox'] })
const page = await browser.newPage({ viewport: { width: 1440, height: 900 } })
page.on('console', msg => { void log('browser-console.log', `${msg.type()}: ${safe(msg.text())}`) })
page.on('pageerror', error => { void log('browser-console.log', `pageerror: ${safe(error.message)}`) })
page.on('response', response => {
  const request = response.request()
  const path = new URL(response.url()).pathname.replace(/[A-Za-z0-9_\-]{16,}/g, '[redacted]')
  void log('browser-network.log', `${request.method()} ${path} ${response.status()}`)
})
page.on('pageerror', error => console.error('pageerror:', error.message))
page.on('response', response => { if (response.status() >= 400) console.error('HTTP', response.status(), new URL(response.url()).pathname) })
let modelReads = 0
page.on('request', r => { if (r.method() === 'POST' && /\/machines\/m1\/agents\/deepseek\/run-options/.test(r.url())) modelReads++ })
await page.addInitScript(({origin}) => {
  window.__KITE_RUNTIME__ = { apiBase: `${origin}/v1`, wsBase: origin.replace('http:', 'ws:') + '/v1/web/connect', accountBaseUrl: origin, ecoUrls: { keytail: 'https://keytail.invalid' } }
  window.addEventListener('message', event => {
    if (event.origin === 'https://keytail.invalid' && ['ready', 'result'].includes(event.data?.type)) {
      const frame = document.querySelector('[data-testid="key-edit-dialog"] iframe')
      const sourceMatches = frame?.contentWindow === event.source
      const channelMatches = frame && new URL(frame.src).hash.slice(4) === event.data.ch
      console.info('G6 frame message', event.data.type, 'source', !!sourceMatches, 'channel', !!channelMatches)
    }
  })
}, { origin })
await page.route('https://keytail.invalid/**', route => route.fulfill({ contentType: 'text/html', body: '<!doctype html><button id="save">Save</button><script>const ch=location.hash.slice(4);const ready=()=>parent.postMessage({v:1,ch,type:"ready"},"*");addEventListener("message",e=>{if(e.data?.type==="init"&&e.data.ch===ch)ready()});ready();document.querySelector("#save").onclick=()=>{console.info("G6 frame save clicked");parent.postMessage({v:1,ch,type:"result",outcome:"updated"},"*")}</script>' }))
try {
  await page.goto(origin + '/devices', { waitUntil: 'domcontentloaded' })
  await page.getByTestId('consent-privacy').check()
  await page.getByTestId('consent-terms').check()
  await page.getByTestId('consent-continue').click()
  await page.getByTestId('consent-continue').waitFor({ state: 'detached' })
  await page.getByTestId('uimode-pick-easy').click()
  await page.getByTestId('uimode-gate').waitFor({ state: 'detached' })
  await page.locator('.tut-skip').click()
  await page.locator('.tut-backdrop').waitFor({ state: 'detached' })
  const support = async () => page.evaluate(async () => (await fetch('/v1/agent-keys/deepseek/support', { headers: { Authorization: 'Bearer alice' } })).json())
  const before = await support()
  // The old page must first receive the pending decision before it can retain
  // the completed card when the relay publishes its terminal update.
  await page.getByTestId('topbar-waiting').waitFor({ state: 'visible' })
  await page.getByTestId('dev-pc').first().click()
  await page.getByTestId('dev-settings').click()
  await page.getByTestId('agent-key-replace').click()
  const readsBeforeSwitch = modelReads
  await page.request.post(origin + '/__fixture/switch')
  const editor = page.getByTestId('key-edit-dialog')
  // The iframe can render its button before the old page has accepted the
  // channel handshake; only click once its message listener is ready.
  await editor.locator('[data-testid="keytail-frame"].ready').waitFor()
  // The old dialog scales during entry. Playwright's iframe-local stability
  // check does not account for motion of its outer document ancestors.
  await editor.locator('.ke-card').evaluate(async element => {
    await Promise.all(element.getAnimations({ subtree: true }).map(animation => animation.finished))
  })
  const frame = editor.frameLocator('[data-testid="keytail-frame"] iframe')
  const modelRead = page.waitForRequest(r => r.method() === 'POST' && /\/machines\/m1\/agents\/deepseek\/run-options/.test(r.url())).then(() => null, error => error)
  console.log('G6: saving the replacement frame')
  await frame.locator('#save').click()
  console.log('G6: waiting for the replacement frame to close')
  await editor.waitFor({ state: 'detached' })
  const after = await support()
  assert.ok(after.binding.authSeq > before.binding.authSeq, 'old authSeq did not advance')
  const modelReadError = await modelRead
  if (modelReadError) throw modelReadError
  assert.equal(modelReads - readsBeforeSwitch, 1, `old page model refresh count ${modelReads - readsBeforeSwitch}`)
  // The old machine-settings dialog closes when its backdrop is clicked.
  await page.locator('.ctx-mask').click({ position: { x: 5, y: 5 } })
  await page.locator('.ctx-mask').waitFor({ state: 'detached' })
  await page.getByTestId('topbar-waiting').click()
  const card = page.getByTestId('agent-key-card')
  await card.waitFor()
  assert.equal(await card.getAttribute('data-state'), 'pending', 'old page did not retain the pending card')
  await page.request.post(origin + '/__fixture/flush-decisions')
  await page.waitForFunction(() => document.querySelector('[data-testid="agent-key-card"]')?.getAttribute('data-state') === 'completed')
  console.log('G6 PASS: old authSeq advanced, exactly one model refresh, replacement card completed')
} finally {
  console.log('G6 page:', page.url(), (await page.locator('body').innerText().catch(() => '')).slice(0, 2000))
  await page.request.post(origin + '/__fixture/done').catch(() => {})
  await browser.close()
}
