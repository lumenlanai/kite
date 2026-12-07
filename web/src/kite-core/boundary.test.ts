import { posix } from 'node:path'
import ts from 'typescript'
import { expect, it } from 'vitest'

const sources = import.meta.glob<string>(['../**/*.{ts,vue}', '!../**/*.d.ts'], {
  query: '?raw',
  import: 'default',
  eager: true,
})

// 网页源码按去向分三张表（以 2b 设计为准），其余都是核心：
// teamOnly / cloudOnly 归各版私仓；shared 是两版都用、按运行的版本自己调整的账号 SDK 与桌面壳，归核心。
const teamOnly = [
  /^(editions\/team|components\/team|views\/team)\//,
  /^(api\/team[A-Za-z]*|stores\/team|i18n\/team|lib\/team[A-Za-z]*|lib\/assetSeal|composables\/useTeam[A-Za-z]*|util\/teamStartFailure)\.ts$/,
]
const privateManifests = import.meta.glob<{ privatePaths: RegExp[] }>('../editions/cloud/ownership.fixture.ts', { eager: true })
const cloudOnly = Object.values(privateManifests).flatMap(manifest => manifest.privatePaths)
const shared = [/^lib\/(sdk|account-sdk|sdkAuth)\.ts$/, /^shell\//]
// 个人版：不引公网 / 团队区；它和核心都不引平台账号 SDK（个人版只连自建 relay 的登录，打包时不该把平台 SDK 带进来）。
const soloOnly = /^(editions\/solo\/|i18n\/solo\.ts$)/
const platformSdk = /^lib\/(sdk|account-sdk|sdkAuth)$/
// 核心与 shared 另外不读版本判断。例外只有两处：入口按版本选择要启动的那一版；账号 SDK 在团队版没注入账号地址时不回落公网账号域名。
// 入口本身同样受上面的导入规则约束：各版入口由 editionEntries.ts 的 import.meta.glob 按目录装配，入口不直接导入任何一版。
const versionCheck = /^lib\/(edition|devEdition)$/
const versionReaders = new Set(['main.ts → lib/devEdition', 'kite-core/index.ts → lib/devEdition', 'main.ts → lib/edition', 'lib/sdk.ts → lib/edition'])
const owner = (file: string) => {
  const path = /\.(ts|vue)$/.test(file) ? file : `${file}.ts`
  return soloOnly.test(path) ? 'solo' : teamOnly.some((re) => re.test(path)) ? 'team' : cloudOnly.some((re) => re.test(path)) ? 'cloud' : shared.some((re) => re.test(path)) ? 'shared' : 'core'
}
const isPrivate = (o: string) => o === 'team' || o === 'cloud' || o === 'solo'

const scriptOf = (file: string, source: string) =>
  file.endsWith('.vue') ? [...source.matchAll(/<script\b[^>]*>([\s\S]*?)<\/script>/g)].map((m) => m[1]).join('\n') : source

it('网页核心不导入版本私有模块，各版私有模块互不导入；核心与个人版不导入平台账号 SDK', () => {
  const violations = Object.entries(sources).flatMap(([key, source]) => {
    const file = key.replace(/^\.\.\//, '')
    const isTest = /\.(?:test|spec)\.ts$/.test(file)
    if (!isTest && file.startsWith('test/')) return []
    const from = owner(file)
    return ts.preProcessFile(scriptOf(file, source), true, true).importedFiles
      .map(({ fileName }) => fileName)
      .filter((name) => {
        const target = (name.startsWith('@/') ? name.slice(2) : name.startsWith('.') ? posix.normalize(posix.join(posix.dirname(file), name)) : name).replace(/\.ts$/, '')
        if (!isPrivate(from) && versionCheck.test(target)) return !versionReaders.has(`${file} → ${target}`)
        if (isTest) {
          const edition = /^editions\/(cloud|team)(?:\/|$)/.exec(target)?.[1]
          return edition !== undefined && from !== edition
        }
        const to = owner(target)
        if ((from === 'solo' || from === 'core') && platformSdk.test(target)) return true
        if (isPrivate(from)) return isPrivate(to) && to !== from
        return isPrivate(to)
      })
      .map((name) => `${file} → ${name}`)
  })
  expect(Object.keys(sources).length).toBeGreaterThan(500)
  expect(violations).toEqual([])
})
