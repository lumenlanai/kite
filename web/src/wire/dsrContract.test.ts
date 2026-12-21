import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import ts from 'typescript'
import { beforeAll, describe, expect, it } from 'vitest'
import { AGENT_READINESS_VERSION, DAEMON_GENERATION_PREFIX, DSR_ERROR_CODES, DSR_PROVIDER_FAILURE_CODES } from './events'

type Field = { type: string; optional: boolean }
type Contract = {
  version: number
  structures: Record<string, { fields: Record<string, Field>; select?: string[] }>
  frames: Record<string, string>
  errorCodes: string[]
  providerCodes: string[]
  phases: string[]
  deliveredOn: string[]
  readinessStates: string[]
  imageSupport: string[]
  readinessItems: string[]
}
const contract = JSON.parse(readFileSync(resolve(process.cwd(), '../contracts/dsr-wire-v1.json'), 'utf8')) as Contract
const path = resolve(process.cwd(), 'src/wire/events.ts')
let checker: ts.TypeChecker
let exportsByName: Map<string, ts.Symbol>
let source: ts.SourceFile
beforeAll(() => {
  // Compare the compiler's semantic types, never source substrings or regexes.
  const program = ts.createProgram([path], { strict: true, target: ts.ScriptTarget.ESNext, module: ts.ModuleKind.ESNext, moduleResolution: ts.ModuleResolutionKind.Bundler, skipLibCheck: true })
  checker = program.getTypeChecker()
  source = program.getSourceFile(path)!
  exportsByName = new Map(checker.getExportsOfModule(checker.getSymbolAtLocation(source)!).map(symbol => [symbol.name, symbol]))
}, 30000)
function exportedType(name: string): ts.Type {
  const exported = exportsByName.get(name)
  expect(exported, `missing exported type ${name}`).toBeDefined()
  const symbol = exported!.flags & ts.SymbolFlags.Alias ? checker.getAliasedSymbol(exported!) : exported! // 拆到别的文件里再导出的类型
  return checker.getDeclaredTypeOfSymbol(symbol)
}
function shape(type: ts.Type): string {
  if (type.flags & ts.TypeFlags.Any) return 'any'
  if (type.flags & ts.TypeFlags.Unknown) return 'unknown'
  const t = checker.getNonNullableType(type)
  const parts = t.isUnion() ? t.types : [t]
  if (parts.every(p => !!(p.flags & ts.TypeFlags.StringLike))) return 'string'
  if (parts.every(p => !!(p.flags & ts.TypeFlags.NumberLike))) return 'number'
  if (parts.every(p => !!(p.flags & ts.TypeFlags.BooleanLike))) return 'boolean'
  if (checker.isArrayType(t)) return shape(checker.getTypeArguments(t as ts.TypeReference)[0]!) + '[]'
  return t.getSymbol()?.name ?? checker.typeToString(t)
}
function literals(name: string): string[] {
  const type = exportedType(name)
  return (type.isUnion() ? type.types : [type]).map(t => (t as ts.StringLiteralType).value).sort()
}
describe('DSR Go / TypeScript contract v1', () => {
  it('WT wait snapshot uses the shared wire item and permission shape', () => {
    const fields = Object.fromEntries(exportedType('SessionWaits').getProperties().map((symbol) => [symbol.name, {
      type: shape(checker.getTypeOfSymbolAtLocation(symbol, symbol.valueDeclaration ?? source)),
      optional: !!(symbol.flags & ts.SymbolFlags.Optional),
    }]))
    expect(fields).toEqual({ sessionId: { type: 'string', optional: false }, epoch: { type: 'string', optional: false }, rev: { type: 'number', optional: false }, items: { type: 'ConvItem[]', optional: false }, snapshotId: { type: 'string', optional: true }, part: { type: 'number', optional: true }, parts: { type: 'number', optional: true } })
    const permission = exportedType('ConvItem').getProperty('permission')!
    expect(shape(checker.getTypeOfSymbolAtLocation(permission, permission.valueDeclaration ?? source))).toBe('PermissionRequest')
    expect(!!(permission.flags & ts.SymbolFlags.Optional)).toBe(true)
    for (const [owner, name] of [['ConvItem', 'permissionDecision'], ['ConvOption', 'decision']] as const) {
      const field = exportedType(owner).getProperty(name)!
      expect(shape(checker.getTypeOfSymbolAtLocation(field, field.valueDeclaration ?? source))).toBe('string')
      expect(!!(field.flags & ts.SymbolFlags.Optional)).toBe(true)
    }
    for (const [name, type] of [['restoreId', 'string'], ['restorePart', 'number'], ['restoreParts', 'number']] as const) {
      const field = exportedType('ConvSnapshotRequest').getProperty(name)!
      expect(shape(checker.getTypeOfSymbolAtLocation(field, field.valueDeclaration ?? source))).toBe(type)
      expect(!!(field.flags & ts.SymbolFlags.Optional)).toBe(true)
    }
  })
  for (const [name, expected] of Object.entries(contract.structures)) {
    it(`${name}: every field, type and optional flag matches Go`, () => {
      const fields: Record<string, Field> = {}
      for (const symbol of exportedType(name).getProperties()) {
        if (expected.select && !expected.select.includes(symbol.name)) continue
        fields[symbol.name] = { type: shape(checker.getTypeOfSymbolAtLocation(symbol, symbol.valueDeclaration ?? source)), optional: !!(symbol.flags & ts.SymbolFlags.Optional) }
      }
      expect(fields, `${name} field contract mismatch`).toEqual(expected.fields)
    })
  }
  it('error code sets equal Go, without duplicates', () => {
    expect([...DSR_ERROR_CODES].sort()).toEqual([...contract.errorCodes].sort())
    expect(new Set(DSR_ERROR_CODES).size).toBe(DSR_ERROR_CODES.length)
    expect([...DSR_PROVIDER_FAILURE_CODES].sort()).toEqual([...contract.providerCodes].sort())
  })
  it('frame registry, enums, version and generation prefix match', () => {
    const frames = literals('WireType')
    for (const name of Object.keys(contract.frames)) expect(frames).toContain(name)
    expect(literals('SessionPhaseValue')).toEqual([...contract.phases].sort())
    expect(literals('DeliveredOn')).toEqual([...contract.deliveredOn].sort())
    expect(literals('ReadinessState')).toEqual([...contract.readinessStates].sort())
    expect(literals('ImageSupport')).toEqual([...contract.imageSupport].sort())
    expect(literals('ReadinessItemID')).toEqual([...contract.readinessItems].sort())
    expect(AGENT_READINESS_VERSION).toBe(contract.version)
    expect(DAEMON_GENERATION_PREFIX).toBe('d:')
  })
})

describe('group wire', () => {
  const group = JSON.parse(readFileSync(resolve(process.cwd(), '../contracts/group-wire-v1.json'), 'utf8')) as { structures: Record<string, { fields: Record<string, Field> }> }
  // meta 是 Record<string, string>：别名类型不能按符号名比，直接取编译器写出的类型文本。
  const groupShape = (type: ts.Type): string => (checker.getNonNullableType(type).aliasSymbol?.name === 'Record' ? checker.typeToString(checker.getNonNullableType(type)) : shape(type))
  it('every group structure matches Go field by field, and group.event is a registered frame', () => {
    expect(literals('WireType')).toContain('group.event')
    for (const [name, expected] of Object.entries(group.structures)) {
      const fields: Record<string, Field> = {}
      for (const symbol of exportedType(name).getProperties()) {
        fields[symbol.name] = { type: groupShape(checker.getTypeOfSymbolAtLocation(symbol, symbol.valueDeclaration ?? source)), optional: !!(symbol.flags & ts.SymbolFlags.Optional) }
      }
      expect(fields, `${name} field contract mismatch`).toEqual(expected.fields)
    }
  })
})

describe('bot wire', () => {
  const bot = JSON.parse(readFileSync(resolve(process.cwd(), '../contracts/bot-wire-v1.json'), 'utf8')) as { structures: Record<string, { fields: Record<string, Field> }> }
  it('every automation structure matches Go field by field, and bot.event is a registered frame', () => {
    expect(literals('WireType')).toContain('bot.event')
    for (const [name, expected] of Object.entries(bot.structures)) {
      const fields: Record<string, Field> = {}
      for (const symbol of exportedType(name).getProperties()) {
        fields[symbol.name] = { type: shape(checker.getTypeOfSymbolAtLocation(symbol, symbol.valueDeclaration ?? source)), optional: !!(symbol.flags & ts.SymbolFlags.Optional) }
      }
      expect(fields, `${name} field contract mismatch`).toEqual(expected.fields)
    }
  })
})

describe('watchlist wire', () => {
  const watchlist = JSON.parse(readFileSync(resolve(process.cwd(), '../contracts/watchlist-wire-v1.json'), 'utf8')) as { structures: Record<string, { fields: Record<string, Field> }> }
  it('every watchlist structure matches Go field by field, and session.watchlist is a registered frame', () => {
    expect(literals('WireType')).toContain('session.watchlist')
    for (const [name, expected] of Object.entries(watchlist.structures)) {
      const fields: Record<string, Field> = {}
      for (const symbol of exportedType(name).getProperties()) {
        fields[symbol.name] = { type: shape(checker.getTypeOfSymbolAtLocation(symbol, symbol.valueDeclaration ?? source)), optional: !!(symbol.flags & ts.SymbolFlags.Optional) }
      }
      expect(fields, `${name} field contract mismatch`).toEqual(expected.fields)
    }
  })
})
