import { describe, expect, it } from 'vitest'
import { mockReadiness } from '../api/mockReadiness'
import { catalogDefaultEffort, catalogLabel, imageSupportOf, readinessExpired, readinessView } from './agentReadiness'
import { rowOfReadiness } from './modelPick'
import type { AgentReadiness } from '../wire/events'

const M = 'm1'
const view = (scene: Parameters<typeof mockReadiness>[2]) => readinessView(mockReadiness(M, 'deepseek', scene))

describe('就绪检查投影', () => {
  it('六项全 ok：就绪，没有缺项，可以开始', () => {
    const v = view('ready')
    expect(v).toMatchObject({ state: 'ready', canStart: true })
    expect(v.gaps).toEqual([])
  })
  it('缺密钥：挡住开始，缺项是 key_bound；后面查不了的两项不另说', () => {
    const v = view('no_key')
    expect(v.state).toBe('blocked')
    expect(v.canStart).toBe(false)
    expect(v.gaps.filter((g) => g.state === 'failed').map((g) => g.code)).toEqual(['key_missing'])
  })
  it('余额不足带回余额；未安装；要先更新云鸢', () => {
    expect(view('low_balance').gaps[0]).toMatchObject({ id: 'balance', code: 'quota_exhausted', detail: { currency: 'CNY', amount: '0.00' } })
    expect(view('not_installed')).toMatchObject({ state: 'blocked', canStart: false })
    expect(view('not_installed').gaps[0]!.code).toBe('runtime_missing')
    expect(view('update_required').gaps[0]!.code).toBe('daemon_update_required')
  })
  it('查不了（unknown）：允许开始，不算就绪', () => {
    const v = view('unknown')
    expect(v.state).toBe('unknown')
    expect(v.canStart).toBe(true)
  })
  it('没有结果：none，不可开始（由调用方按「检查中」处理）', () => {
    expect(readinessView(null)).toEqual({ state: 'none', gaps: [], canStart: false })
  })
  it('残缺的结果（缺项）不能被当成全部 ok', () => {
    const r: AgentReadiness = { ...mockReadiness(M, 'deepseek', 'ready'), ready: true }
    r.items = r.items.filter((i) => i.id !== 'balance')
    const v = readinessView(r)
    expect(v.state).not.toBe('ready')
    expect(v.gaps.map((g) => g.id)).toEqual(['balance'])
  })
  it('失败项没带码时按项给默认码，不留下「失败了却没话说」的一行', () => {
    const r = mockReadiness(M, 'deepseek', 'ready')
    r.items = r.items.map((i) => (i.id === 'key_valid' ? { id: 'key_valid', state: 'failed' } : i))
    expect(readinessView(r).gaps[0]!.code).toBe('key_invalid')
  })
  it('过期判断', () => {
    const r = mockReadiness(M, 'deepseek', 'ready', 1000)
    expect(readinessExpired(r, 1000 + 599_999)).toBe(false)
    expect(readinessExpired(r, 1000 + 600_000)).toBe(true)
    expect(readinessExpired(null, 0)).toBe(true)
  })
})

describe('本机密钥（无已保存密钥的账号）的就绪回包', () => {
  const served = (items: string): AgentReadiness =>
    JSON.parse(
      `{"version":1,"checkId":"rd_local","machineId":"m1","agent":"deepseek","checkedAt":1000,"expiresAt":601000,"ready":true,"items":[${items}],"catalog":{"digest":"sha256:fixture","default":{"model":"deepseek-v4-pro","effort":"high"},"models":[{"id":"deepseek-v4-pro","label":"DeepSeek V4 Pro","efforts":["high"],"image":"unknown"}]}}`,
    ) as AgentReadiness
  const item = (id: string, state = 'ok', code?: string) => `{"id":"${id}","state":"${state}"${code ? `,"code":"${code}"` : ''}}`
  it('六项全 ok（key_bound 由本机判 ok）：可以开始', () => {
    const items = ['runtime', 'key_bound', 'key_exchange', 'key_valid', 'balance', 'catalog'].map((id) => item(id)).join(',')
    expect(readinessView(served(items))).toMatchObject({ state: 'ready', canStart: true })
  })
  it('本机没有密钥（key_bound=failed/key_missing）：挡住开始', () => {
    const items = [
      item('runtime'),
      item('key_bound', 'failed', 'key_missing'),
      item('key_exchange'),
      item('key_valid', 'unknown', 'check_unavailable'),
      item('balance', 'unknown', 'check_unavailable'),
      item('catalog', 'unknown', 'check_unavailable'),
    ].join(',')
    const v = readinessView({ ...served(items), ready: false })
    expect(v.canStart).toBe(false)
    expect(v.gaps.filter((g) => g.state === 'failed').map((g) => g.code)).toEqual(['key_missing'])
  })
})

describe('模型清单只认就绪检查', () => {
  const r = mockReadiness(M, 'deepseek', 'no_image')
  it('整理成下拉那一行：取值原样、没有重复', () => {
    r.catalog!.models.push({ ...r.catalog!.models[0]! })
    const row = rowOfReadiness(M, 'deepseek', r.catalog!)
    expect(row.models).toEqual(['deepseek-flash', 'deepseek-v4-pro'])
    expect(new Set(row.models).size).toBe(row.models.length)
    expect(row.modelEfforts).toEqual({ 'deepseek-flash': ['off', 'low', 'high', 'max'], 'deepseek-v4-pro': ['off', 'low', 'high', 'max'] })
    expect(row.defaultModel).toBe('deepseek-flash')
  })
  it('显示名用 label；清单里没有就退回原值', () => {
    expect(catalogLabel(r.catalog, 'deepseek-flash')).toBe('DeepSeek V4.1 Flash')
    expect(catalogLabel(r.catalog, 'other')).toBe('other')
  })
  it('能否看图只认清单；没选模型按默认模型；未报告是 unknown', () => {
    expect(imageSupportOf(r.catalog, 'deepseek-flash')).toBe('no')
    expect(imageSupportOf(r.catalog, '')).toBe('no')
    expect(imageSupportOf(r.catalog, 'deepseek-v4-pro')).toBe('unknown')
    expect(imageSupportOf(null, 'x')).toBe('unknown')
  })
  it('默认深度只对默认模型给', () => {
    expect(catalogDefaultEffort(r.catalog, '')).toBe('high')
    expect(catalogDefaultEffort(r.catalog, 'deepseek-v4-pro')).toBe('')
  })
})
