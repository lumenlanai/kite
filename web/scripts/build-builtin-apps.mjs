// 把自带应用打成插件包。apps/ 下每个带 plugin/plugin.json 的目录是一个应用，各出一个
// <名>-<版本>.zip 和一份未签名的 <名>-release.json（签名与上架在发布环节另做）。
// 包里是：plugin.json、mcp.json（有就带）、assets/ 与界面文件 ui/main.html（取自 apps/<目录>/dist/index.html，单个自包含文件，路径见 VIEW_PATH）。
// 文件顺序与时间戳固定，同样的输入得到同样的 zip。
// 用法（在 web/ 下，先 pnpm build:apps）：node scripts/build-builtin-apps.mjs [--out <目录>] [--min-core <核心版本>]
// 不给 --out 时各应用写到自己的 apps/<目录>/dist/plugin。
import { createHash } from 'node:crypto'
import { existsSync } from 'node:fs'
import { readdir, readFile, mkdir, writeFile } from 'node:fs/promises'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import JSZip from 'jszip'

const web = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const appsDir = join(web, 'apps')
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

const out = option('--out', '')
const minCore = option('--min-core', process.env.KITE_MIN_CORE ?? '')

async function build(app) {
  const pluginDir = join(appsDir, app, 'plugin')
  const viewFile = join(appsDir, app, 'dist/index.html')
  const target = out ? resolve(out) : join(appsDir, app, 'dist/plugin')

  const manifestBytes = await readFile(join(pluginDir, 'plugin.json'))
  const manifest = JSON.parse(manifestBytes.toString('utf8'))
  const view = await readFile(viewFile).catch(() => {
    throw new Error(`没有 apps/${app}/dist/index.html：先在 web/ 下运行 pnpm build:apps`)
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
  await mkdir(target, { recursive: true })
  await writeFile(join(target, zipName), archive)
  await writeFile(join(target, `${manifest.name}-release.json`), `${JSON.stringify(release, null, 2)}\n`)
  console.log(`${zipName} ${archive.length} bytes · sha256 ${release.artifacts[0].sha256}`)
}

const apps = (await readdir(appsDir, { withFileTypes: true }))
  .filter((entry) => entry.isDirectory() && existsSync(join(appsDir, entry.name, 'plugin/plugin.json')))
  .map((entry) => entry.name)
  .sort()
if (!apps.length) throw new Error('apps/ 下没有可打包的应用')
for (const app of apps) await build(app)
