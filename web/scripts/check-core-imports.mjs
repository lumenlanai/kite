import { execFileSync } from 'node:child_process'
import { readFileSync } from 'node:fs'
import { posix as path } from 'node:path'
import { pathToFileURL } from 'node:url'

const webRoot = 'web/'
const coreAliasPattern = /(?:\b(?:from|declare\s+module)\s+|\bimport\s*(?:\(\s*)?|\bvi\.(?:mock|doMock|unmock|doUnmock|importActual|importMock)(?:<[^>]*>)?\(\s*|\bimport\.meta\.glob\(\s*|\burl\(\s*)(['"`])(@\/[^'"`\r\n]+)\1/g
export function coreAliasReferences(file, source) {
  if (!file.startsWith('src/')) return []
  return [...source.matchAll(coreAliasPattern)].map(match => {
    const specifier = match[2]
    const offset = match.index + match[0].lastIndexOf(specifier)
    const line = source.slice(0, offset).split('\n').length
    const column = offset - source.lastIndexOf('\n', offset)
    return `${webRoot}${file}::${specifier}:${line}:${column}`
  })
}

// 规则三：网页包只发 web/ 子树，非测试源码的相对引用不得解析到 web/ 之外。
const relativePattern = /(?:\b(?:from|declare\s+module)\s+|\bimport\s*(?:\(\s*)?|\bimport\.meta\.glob\(\s*|\burl\(\s*)(['"`])(\.\.?\/[^'"`\r\n]+)\1/g
export function escapingReferences(file, source) {
  if (!file.startsWith('src/') || /\.(?:test|spec)\.|\/test\//.test(file)) return []
  return [...source.matchAll(relativePattern)]
    .map(match => match[2])
    .filter(specifier => path.normalize(path.join(path.dirname(file), specifier)).startsWith('../'))
    .map(specifier => `${webRoot}${file}::${specifier}`)
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const root = process.argv[2] || process.cwd()
  const files = execFileSync('git', ['ls-files', '-z', '--', webRoot + 'src'], { cwd: root, encoding: 'utf8' })
    .split('\0').filter(file => /\.(?:[cm]?[jt]sx?|vue|css|scss)$/.test(file))
  const keys = files.flatMap(file => {
    const rel = file.slice(webRoot.length)
    const source = readFileSync(path.join(root, file), 'utf8')
    return [...coreAliasReferences(rel, source), ...escapingReferences(rel, source)]
  })
  process.stdout.write(JSON.stringify(keys.sort()) + '\n')
}
