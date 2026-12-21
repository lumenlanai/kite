// 把运维应用打成自带插件包：ops-<版本>.zip，并写一份未签名的 release.json（签名与上架在发布环节另做）。
// 包里是：plugin.json、mcp.json（有就带）、assets/ 与界面文件 ui/main.html（取自 apps/ops/dist/index.html，单个自包含文件，路径见 VIEW_PATH）。
// 文件顺序与时间戳固定，同样的输入得到同样的 zip。
// 用法（在 web/ 下，先 pnpm build:apps）：node scripts/build-ops-plugin.mjs [--out <目录>] [--min-core <核心版本>]
import { createHash } from 'node:crypto'
import { readdir, readFile, mkdir, writeFile } from 'node:fs/promises'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import JSZip from 'jszip'

const web = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const pluginDir = join(web, 'apps/ops/plugin')
const viewFile = join(web, 'apps/ops/dist/index.html')
const VIEW_PATH = 'com.lumenlan.kite/ui/main.html'
const ORIGIN = 'https://plugins.lumenlan.com'

function option(name, fallback) {
  const at = process.argv.indexOf(name)
  return at >= 0 && process.argv[at + 1] ? process.argv[at + 1] : fallback
}
const sha256 = (data) => createHash('sha256').update(data).digest('hex')

async function walk(dir, prefix = '') {
  const found = []
  for (const entry of await readdir(dir, { withFileTypes: true })) {
    const name = prefix ? `${prefix}/${entry.name}` : entry.name
    if (entry.isDirectory()) found.push(...(await walk(join(dir, entry.name), name)))
    else if (entry.isFile()) found.push(name)
  }
  return found
}

const out = resolve(option('--out', join(web, 'apps/ops/dist/plugin')))
const minCore = option('--min-core', process.env.KITE_MIN_CORE ?? '')

const manifestBytes = await readFile(join(pluginDir, 'plugin.json'))
const manifest = JSON.parse(manifestBytes.toString('utf8'))
const view = await readFile(viewFile).catch(() => {
  throw new Error('没有 apps/ops/dist/index.html：先在 web/ 下运行 pnpm build:apps')
})

const files = new Map([[VIEW_PATH, view]])
for (const name of await walk(pluginDir)) files.set(name, await readFile(join(pluginDir, name)))

const zip = new JSZip()
const stamp = new Date(Date.UTC(2026, 0, 1, 0, 0, 0))
for (const name of [...files.keys()].sort()) {
  zip.file(name, files.get(name), { date: stamp, createFolders: false, unixPermissions: 0o644 })
}
const archive = await zip.generateAsync({ type: 'nodebuffer', compression: 'DEFLATE', compressionOptions: { level: 9 }, platform: 'UNIX' })

const zipName = `${manifest.name}-${manifest.version}.zip`
const release = {
  name: manifest.name,
  version: manifest.version,
  protocol: manifest.extensions['com.lumenlan.kite'].protocol,
  ...(minCore ? { minCore } : {}),
  source: 'official',
  manifestSha256: sha256(manifestBytes),
  artifacts: [{ platform: 'any', url: `${ORIGIN}/v1/packages/${manifest.name}/${manifest.version}/${zipName}`, sha256: sha256(archive) }],
}
await mkdir(out, { recursive: true })
await writeFile(join(out, zipName), archive)
await writeFile(join(out, 'release.json'), `${JSON.stringify(release, null, 2)}\n`)
console.log(`${zipName} ${archive.length} bytes · sha256 ${release.artifacts[0].sha256}`)
