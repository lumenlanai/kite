import { spawn } from 'node:child_process'
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE)
const base = process.env.BASE_URL
const b = await chromium.launch({ args: ['--no-sandbox'] })
const json = (d) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(d) })
const HELLO = `<p id="shown">ok</p><script>let n=0;addEventListener('message',e=>{const p=e.ports[0];if(!p)return;p.onmessage=m=>{if(m.data.id===1){p.postMessage({jsonrpc:'2.0',method:'ui/notifications/initialized'});setInterval(()=>p.postMessage({jsonrpc:'2.0',id:'c'+(++n),method:'tools/call',params:{name:'list_entries',arguments:{}}}),100)}}});parent.postMessage({jsonrpc:'2.0',id:1,method:'ui/initialize',params:{}},'*')</script>`
const APP = { 时机一: "<script>location.href='https://elsewhere.example/'</script>", 时机二: "<script>addEventListener('load',()=>setTimeout(()=>{location.href='https://elsewhere.example/'},50))</script>" }
async function open(html) {
  const p = await b.newPage(), calls = [], went = []
  await p.route('https://elsewhere.example/**', (r) => { went.push(1); return r.fulfill({ contentType: 'text/html', body: HELLO }) })
  await p.route('**/apps/*/views/*:open', (r) => r.fulfill(json({ url: '/v1/apps/views/x', expiresAt: new Date(Date.now() + 6e4).toISOString(), sha256: '', version: '1.0.0' })))
  await p.route('**/apps/views/*', (r) => r.fulfill({ contentType: 'text/html', body: html }))
  await p.route('**/apps/*/state/*', (r) => r.fulfill(json({ state: null, maxBytes: 65536 })))
  await p.route('**/apps/*/calls', (r) => { calls.push(1); return r.fulfill(json({ status: 'done', result: {} })) })
  await p.goto(`${base}/apps/release-calendar?mock=1&apps=1`)
  await p.locator('[data-testid="app-frame"], [data-testid="app-notice"]').first().waitFor({ timeout: 60000 })
  return { p, calls, went }
}
for (const [name, html] of Object.entries(APP)) {
  let got = 0, out = 0
  await Promise.all([0, 1].map(async () => { for (let i = 0; i < 5; i++) { const { p, calls, went } = await open(html); await p.waitForTimeout(5000); if (calls.length) got++; if (went.length) out++; await p.close() } }))
  console.log(`DIAG 打开别的地址 ${name}：打开 ${out}/10，调到工具 ${got}/10`)
}
{
  const { p } = await open(HELLO)
  await p.waitForTimeout(1500)
  console.log('DIAG 页面上的限制', await p.evaluate(() => [...document.querySelectorAll('meta[http-equiv]')].map((m) => m.content)))
  const texts = await p.evaluate(async () => {
    const { buildSandboxedHtmlDoc } = await import('/src/util/sandboxHtml.ts'), { buildMailFrameDocument } = await import('/src/util/mailBody.ts')
    for (const [id, doc] of [['file', buildSandboxedHtmlDoc('<h1>FILE-PREVIEW</h1>')], ['mail', buildMailFrameDocument('<p>MAIL-BODY</p>')]]) {
      const f = document.createElement('iframe'); f.id = id; f.setAttribute('sandbox', ''); f.srcdoc = doc; document.body.append(f)
      await new Promise((r) => { f.onload = r })
    }
  }).then(async () => [await p.frameLocator('#file').locator('h1').textContent(), await p.frameLocator('#mail').locator('p').textContent()])
  console.log('DIAG 文件预览与邮件正文', texts)
  await p.close()
}
// 本地调试宿主
const host = process.env.DEVHOST
if (host) {
  const dir = process.env.DEVHOST_DIR, { writeFile } = await import('node:fs/promises')
  for (const [name, html] of [['晚到的请求', HELLO.replace(/parent\.postMessage.*?'\*'\)/, (m) => `addEventListener('load',()=>setTimeout(()=>${m},200))`)], ...Object.entries(APP)]) {
    await writeFile(`${dir}/com.lumenlan.kite/ui/main.html`, '<!doctype html>' + html)
    const s = spawn(host, { cwd: dir, env: { ...process.env, KITE_DEVHOST_TOKEN: 'x' }, stdio: 'inherit' })
    await new Promise((r) => setTimeout(r, 1000))
    const p = await b.newPage()
    let went = 0
    await p.route('https://elsewhere.example/**', (r) => { went++; return r.fulfill({ contentType: 'text/html', body: HELLO }) })
    await p.goto('http://127.0.0.1:18792/app/')
    const shown = (await p.request.get('http://127.0.0.1:18792/app/view/main')).status()
    await p.waitForTimeout(3000)
    console.log(`DIAG 调试宿主 ${name}：界面 ${shown}，状态 ${await p.locator('#status').textContent()}，打开了别的地址 ${went} 次`)
    await p.close(); s.kill(); await new Promise((r) => setTimeout(r, 300))
  }
}
await b.close()
