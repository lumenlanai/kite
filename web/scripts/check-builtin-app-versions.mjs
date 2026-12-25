// 随核心发出的应用：内容和上一个正式版不一样，版本号就必须跟着变——目录不收「同一版本、不同摘要」的包。
// 比的是包里每个文件的内容，不比 zip 字节，打包时间之类的包装信息不影响结果。
// 用法（在 web/ 下，先 pnpm build:apps）：node scripts/check-builtin-app-versions.mjs <build-builtin-apps.mjs 的 --out 目录>
import { createHash } from 'node:crypto'
import { readdir, readFile } from 'node:fs/promises'
import { join } from 'node:path'
import JSZip from 'jszip'

const dir = process.argv[2]
if (!dir) throw new Error('用法：node scripts/check-builtin-app-versions.mjs <打包输出目录>')
const repo = process.env.GITHUB_REPOSITORY || 'lumenlanai/kite'

async function get(url, accept) {
  const headers = { accept, 'user-agent': 'kite-ci' }
  if (process.env.GITHUB_TOKEN && url.startsWith('https://api.github.com/')) headers.authorization = `Bearer ${process.env.GITHUB_TOKEN}`
  const res = await fetch(url, { headers })
  if (!res.ok) throw new Error(`${url} 返回 ${res.status}`)
  return res
}

async function contents(zip) {
  const found = new Map()
  for (const entry of Object.values((await JSZip.loadAsync(zip)).files)) {
    if (!entry.dir) found.set(entry.name, createHash('sha256').update(await entry.async('nodebuffer')).digest('hex'))
  }
  return found
}

/** 版本号最高的正式版（草稿与候选版不算）。 */
async function previousRelease() {
  const releases = await (await get(`https://api.github.com/repos/${repo}/releases?per_page=100`, 'application/vnd.github+json')).json()
  const formal = releases.filter((r) => !r.draft && !r.prerelease && /^v\d+\.\d+\.\d+$/.test(r.tag_name))
  formal.sort((a, b) => b.tag_name.localeCompare(a.tag_name, 'en', { numeric: true }))
  if (!formal.length) throw new Error(`${repo} 没有正式版可比`)
  return formal[0]
}

const release = await previousRelease()
const assets = new Map(release.assets.map((a) => [a.name, a.browser_download_url]))
const unchangedVersion = []
for (const file of (await readdir(dir)).filter((f) => f.endsWith('-release.json')).sort()) {
  const current = JSON.parse(await readFile(join(dir, file), 'utf8'))
  if (!assets.has(file)) {
    console.log(`${current.name} ${current.version}：${release.tag_name} 里还没有这个应用`)
    continue
  }
  const published = await (await get(assets.get(file), 'application/octet-stream')).json()
  if (published.version !== current.version) {
    console.log(`${current.name}：${release.tag_name} 是 ${published.version}，现在是 ${current.version}`)
    continue
  }
  const zipName = `${current.name}-${current.version}.zip`
  if (!assets.has(zipName)) throw new Error(`${release.tag_name} 缺少 ${zipName}`)
  const before = await contents(Buffer.from(await (await get(assets.get(zipName), 'application/octet-stream')).arrayBuffer()))
  const after = await contents(await readFile(join(dir, zipName)))
  const changed = [...new Set([...before.keys(), ...after.keys()])].filter((name) => before.get(name) !== after.get(name)).sort()
  if (changed.length) unchangedVersion.push(`${current.name} 的内容和 ${release.tag_name} 不同（${changed.join(', ')}），版本号还是 ${current.version}`)
  else console.log(`${current.name} ${current.version}：和 ${release.tag_name} 相同`)
}
if (unchangedVersion.length) {
  for (const line of unchangedVersion) console.log(`::error::${line}：改 apps/<应用>/plugin/plugin.json 里的版本号`)
  process.exit(1)
}
