import { readFileSync, writeFileSync, existsSync, mkdirSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { describe, expect, it } from 'vitest'
import type { KitePlugin, RouteRow } from '@lumenlanai/kite-web'
import { config } from '../api/config'
import { notifyTargetPath } from '../lib/notifyTarget'
import { parseKiteDeepLink } from '../shell/bridgeAdapter'
import { createKiteRouter } from './index'
import { rewriteLegacyPath } from './legacyRedirects'
import { registryFor } from './routeRegistry'

// 核对各版本插件提供的路由登记表。
// 守门模式和已有条目分别从 modes.json 与基线目录读取。
// report：只把新增违例打到日志，不让测试失败；enforce：新增违例或陈旧基线都失败。
const GATE = 'G-R1'
const guardsDir = resolve(process.cwd(), '../../scripts/guards')

function mode(): 'report' | 'enforce' {
  try {
    const modes = JSON.parse(readFileSync(resolve(guardsDir, 'modes.json'), 'utf8')) as Record<string, string>
    return modes[GATE] === 'enforce' ? 'enforce' : 'report'
  } catch {
    return 'report'
  }
}

function baseline(): Set<string> {
  const path = resolve(guardsDir, 'baselines', `${GATE}.json`)
  if (!existsSync(path)) return new Set()
  return new Set((JSON.parse(readFileSync(path, 'utf8')) as { keys: string[] }).keys)
}

// 用户可见源码（不含测试、路由自身、文案表、mock 数据）：用来核对「入口」真的存在。
const sources = import.meta.glob(
  [
    '/src/**/*.vue',
    '/src/**/*.ts',
    '!/src/**/*.test.ts',
    '!/src/router/**',
    '!/src/editions/team/plugin.ts',
    '!/src/editions/cloud/routes.ts',
    '!/src/i18n/**',
    '!/src/api/mock*.ts',
  ],
  { query: '?raw', import: 'default', eager: true },
) as Record<string, string>

// 先去掉注释再核对入口：被注释掉的 router.push('/x') 不是入口（删掉真实入口、留下旧注释的重构不能逃门）。
function stripComments(text: string): string {
  return text
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/<!--[\s\S]*?-->/g, '')
    .split('\n')
    .map((line) => line.replace(/(^|\s)\/\/.*$/, '$1'))
    .join('\n')
}

const sourceFiles: SourceFile[] = Object.entries(sources).map(([file, text]) => ({ file, text: stripComments(text) }))
const topbar = sourceFiles.find((f) => f.file.endsWith('/components/Topbar.vue'))?.text ?? ''

function staticPrefix(path: string): string {
  const cut = path.indexOf('/:')
  return cut === -1 ? path : path.slice(0, cut + 1)
}

function mentions(text: string, path: string, name?: string): boolean {
  const prefix = staticPrefix(path)
  const escaped = prefix.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  // 带参数的路径（/policy/:kind）前缀以 / 结尾，后面接什么都算；静态路径则不能被更长的单词续上。
  const tail = prefix.endsWith('/') && prefix !== path ? '' : "(?![A-Za-z0-9_-])"
  if (new RegExp(`["'\`]${escaped}${tail}`).test(text)) return true
  return name !== undefined && new RegExp(`name:\\s*["']${name}["']`).test(text)
}

interface RecordLike {
  name?: string | symbol | null
  path: string
  redirect?: unknown
  /** 路由自己的视图文件（/src/views/X.vue）；页面对自己的跳转不算入口。 */
  view?: string
}

interface SourceFile {
  file: string
  text: string
}

/** 从懒加载函数的源码里取出视图文件路径（vitest / vite 转换后都含 "/src/…vue" 字面量）。 */
function viewOf(record: { components?: Record<string, unknown> | null | undefined }): string | undefined {
  const loader = record.components?.default
  const m = typeof loader === 'function' ? /["'](\/src\/[^"']+\.vue)["']/.exec(String(loader)) : null
  return m?.[1]
}

/** 对账：路由记录 × 登记表 × 站内引用。纯函数，便于造数据测检出能力。 */
function audit(
  records: RecordLike[],
  registryRows: RouteRow[],
  sourceFiles: SourceFile[],
  topbarText: string,
): Map<string, string> {
  const found = new Map<string, string>()
  const registry = new Map<string, RouteRow>(registryRows.map((row) => [row.key, row]))
  const seen = new Set<string>()
  for (const record of records) {
    const name = typeof record.name === 'string' ? record.name : undefined
    const key = name ?? record.path
    seen.add(key)
    const row = registry.get(key)
    if (!row) {
      found.set(`unregistered::${key}`, `路由 ${key}（${record.path}）没有在 routeRegistry.ts 登记 page / redirect / dialog`)
      continue
    }
    const isRedirect = record.redirect !== undefined
    if (isRedirect && row.kind === 'page') {
      found.set(`kind::${key}`, `路由 ${key} 实际是重定向，登记成了 page`)
    } else if (!isRedirect && row.kind !== 'page') {
      found.set(`kind::${key}`, `路由 ${key} 实际是页面（有视图），登记成了 ${row.kind}`)
    }
    if (row.kind !== 'page' || isRedirect) continue
    const entry = row.entry
    if (!entry) {
      found.set(`entry::${key}`, `页面 ${key} 没有登记入口（entry）`)
    } else if (entry.via === 'nav') {
      if (!mentions(topbarText, record.path, name)) found.set(`entry::${key}`, `页面 ${key} 登记为顶栏入口，但 Topbar.vue 里没有指向 ${record.path} 的项`)
    } else if (entry.via === 'link') {
      // 页面自己的视图文件里对自己的跳转不算入口。
      if (!sourceFiles.some((f) => f.file !== record.view && mentions(f.text, record.path, name))) {
        found.set(`entry::${key}`, `页面 ${key}（${record.path}）站内没有任何跳转或链接指向它——无入口的页面该删，或改成一跳重定向`)
      }
    } else if (!entry.why.trim()) {
      found.set(`entry::${key}`, `页面 ${key} 登记为站外入口，必须写明 why`)
    }
  }
  for (const row of registryRows) {
    if (!seen.has(row.key)) found.set(`stale::${row.key}`, `登记表里的 ${row.key} 在路由里已不存在，删掉这一行`)
  }
  return found
}

// 每个已安装版本贡献实际插件，四套路由共用一份基线。
const routeFixtures = import.meta.glob<KitePlugin>('../editions/*/routeRegistry.fixture.ts', { eager: true, import: 'default' })
const editionEntries = import.meta.glob('../editions/*/main.ts')

function violations(): Map<string, string> {
  const found = new Map<string, string>()
  const editions = ['cloud', 'team', 'solo']
    .filter(id => `../editions/${id}/main.ts` in editionEntries)
    .map(id => [routeFixtures[`../editions/${id}/routeRegistry.fixture.ts`]!])
  for (const plugins of [[], ...editions]) {
    const router = createKiteRouter(plugins)
    const records = router.getRoutes().map((r) => ({ name: r.name, path: r.path, redirect: r.redirect, view: viewOf(r) }))
    for (const [key, message] of audit(records, registryFor(plugins), sourceFiles, topbar)) found.set(key, message)
  }
  return found
}

describe('G-R1 对账逻辑（造数据）', () => {
  const rows: RouteRow[] = [
    { key: 'home', kind: 'page', entry: { via: 'link' } },
    { key: 'orphan', kind: 'page', entry: { via: 'link' } },
    { key: 'cb', kind: 'page', entry: { via: 'external', why: ' ' } },
    { key: 'noentry', kind: 'page' },
    { key: 'old', kind: 'page', entry: { via: 'link' } },
    { key: 'gone', kind: 'redirect' },
  ]
  const records: RecordLike[] = [
    { name: 'home', path: '/home' },
    { name: 'orphan', path: '/orphan' },
    { name: 'cb', path: '/cb' },
    { name: 'noentry', path: '/noentry' },
    { name: 'old', path: '/old', redirect: '/home' },
    { name: 'brand-new', path: '/brand-new' },
  ]
  it('逮住：未登记、无入口、站外入口没理由、种类与实际不符、登记表陈旧', () => {
    const found = audit(records, rows, [{ file: '/src/a.ts', text: "router.push('/home')" }], '')
    expect([...found.keys()].sort()).toEqual([
      'entry::cb',
      'entry::noentry',
      'entry::orphan',
      'kind::old',
      'stale::gone',
      'unregistered::brand-new',
    ])
  })
  it('只在注释里出现、或页面对自己的跳转，都不算入口', () => {
    const row: RouteRow[] = [{ key: 'old', kind: 'page', entry: { via: 'link' } }]
    const rec: RecordLike[] = [{ name: 'old', path: '/old', view: '/src/views/Old.vue' }]
    const orphan = (files: SourceFile[]) => [...audit(rec, row, files, '').keys()]
    expect(orphan([{ file: '/src/a.ts', text: stripComments("// router.push('/old')") }])).toEqual(['entry::old'])
    expect(orphan([{ file: '/src/a.ts', text: stripComments("/* router.push('/old') */") }])).toEqual(['entry::old'])
    expect(orphan([{ file: '/src/a.vue', text: stripComments("<!-- <router-link to='/old'/> -->") }])).toEqual(['entry::old'])
    expect(orphan([{ file: '/src/views/Old.vue', text: "router.replace('/old')" }])).toEqual(['entry::old'])
    // 对照：真实导航调用、别的文件里的引用都算入口
    expect(orphan([{ file: '/src/a.ts', text: stripComments("router.push('/old') // 去旧页") }])).toEqual([])
    expect(orphan([{ file: '/src/views/Other.vue', text: "router.replace('/old')" }])).toEqual([])
  })

  it('带参数路径与按 name 跳转都算入口', () => {
    const found = audit(
      [{ name: 'policy', path: '/policy/:kind' }, { name: 'files', path: '/files' }],
      [{ key: 'policy', kind: 'page', entry: { via: 'link' } }, { key: 'files', kind: 'page', entry: { via: 'link' } }],
      [{ file: '/src/a.vue', text: 'to="/policy/terms"' }, { file: '/src/b.ts', text: "router.push({ name: 'files' })" }],
      '',
    )
    expect([...found.keys()]).toEqual([])
  })
})

describe('G-R1 路由登记表', () => {
  it('每条路由都登记了 page / redirect / dialog，page 有入口', () => {
    const found = violations()
    const base = baseline()
    if (process.env.UPDATE_GUARD_BASELINE === '1') {
      const path = resolve(guardsDir, 'baselines', `${GATE}.json`)
      mkdirSync(dirname(path), { recursive: true })
      writeFileSync(path, JSON.stringify({ gate: GATE, keys: [...found.keys()].sort() }, null, 2) + '\n')
      return
    }
    const fresh = [...found.entries()].filter(([key]) => !base.has(key))
    const stale = [...base].filter((key) => !found.has(key))
    for (const [, message] of fresh) console.warn(`[${GATE}] ${message}`)
    for (const key of stale) console.warn(`[${GATE}] 基线条目已不再违例，请从 baselines/${GATE}.json 删除: ${key}`)
    if (mode() === 'enforce') {
      expect(fresh.map(([, message]) => message)).toEqual([])
      expect(stale).toEqual([])
    }
  })

  it('旧运维地址原样带参数落到 /apps/ops；应用页是子路径可变的一条路由', () => {
    expect(rewriteLegacyPath('/ops?service=x&tab=calls')).toBe('/apps/ops?service=x&tab=calls')
    expect(rewriteLegacyPath('/ops?connect=aliyun&card=mx_1')).toBe('/apps/ops?connect=aliyun&card=mx_1')
    expect(createKiteRouter([]).resolve('/apps/ops/a/b?c=1').params).toMatchObject({ name: 'ops' })
  })

  it('旧调试页原样带参数与锚点落到 /apps/debug-pages；失效说明页不重定向', async () => {
    expect(rewriteLegacyPath('/debug?ask=vw_1&from=mail#top')).toBe('/apps/debug-pages?ask=vw_1&from=mail#top')
    expect(rewriteLegacyPath('/debug/unavailable?from=x')).toBe('/debug/unavailable?from=x')
    expect(notifyTargetPath({ kind: 'debugAsk', askId: 'vw_1' })).toBe('/apps/debug-pages?ask=vw_1')
    expect(notifyTargetPath({ kind: 'debug' })).toBe('/apps/debug-pages')
    expect(parseKiteDeepLink('lumenlan://kite/debug?ask=vw_1')).toEqual({ kind: 'path', path: '/apps/debug-pages?ask=vw_1' })
    expect(parseKiteDeepLink('lumenlan://kite/apps/debug-pages?ask=vw_1')).toEqual({ kind: 'path', path: '/apps/debug-pages?ask=vw_1' })
    const router = createKiteRouter([])
    const mock = config.mock
    config.mock = true
    try {
      await router.push('/debug?ask=vw_1#top')
      expect(router.currentRoute.value.fullPath).toBe('/apps/debug-pages?ask=vw_1#top')
      await router.push('/debug/unavailable')
      expect(router.currentRoute.value.name).toBe('debug-unavailable')
    } finally {
      config.mock = mock
    }
  })
})
