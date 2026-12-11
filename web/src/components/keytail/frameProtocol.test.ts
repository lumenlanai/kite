import { describe, expect, it } from 'vitest'
import { LEGACY_OUTCOMES, parseFrameMessage } from './frameProtocol'

// 判据（运维接入「先选已有凭据」设计 §4.3）：密钥保管应用在运维绑定框里选好并允许后发 result/bound，
// 键集合恰好是 v、ch、type、outcome、bindingId，外加可选的 credentialId；多一个键或少一个必填键整条丢弃。
// 夹具形态取自密钥保管应用 frameEnvelope 对 bound 的输出（与设计 §4.3 的键集合一致）。
const ORIGIN = 'https://keytail.example'
const SOURCE = {}
const CH = 'ch_test_channel_0123456789'
const BID = 'mb_AbCdEf0123456789'

function parse(data: unknown) {
  return parseFrameMessage({ data, origin: ORIGIN, source: SOURCE }, { origin: ORIGIN, source: SOURCE, ch: CH })
}
const envelope = (extra: Record<string, unknown> = {}) => ({ v: 1, ch: CH, type: 'result', outcome: 'bound', bindingId: BID, ...extra })

describe('框发来的 bound 结果', () => {
  it('只带 bindingId 也合法（旧版网页发出的 bound 没有 credentialId）', () => {
    expect(parse(envelope())).toEqual({ type: 'result', outcome: 'bound', bindingId: BID })
  })

  it('带 credentialId 时原样交出', () => {
    expect(parse(envelope({ credentialId: 'c_abc.123-x' }))).toEqual({ type: 'result', outcome: 'bound', bindingId: BID, credentialId: 'c_abc.123-x' })
  })

  it('缺 bindingId、绑定编号不是 mb_ 开头或格式不对、credentialId 格式不对，整条丢弃', () => {
    expect(parse({ v: 1, ch: CH, type: 'result', outcome: 'bound' })).toBeNull()
    expect(parse(envelope({ bindingId: 'sb_AbCdEf0123456789' }))).toBeNull()
    expect(parse(envelope({ bindingId: 'mb_short' }))).toBeNull()
    expect(parse(envelope({ bindingId: `mb_${'a'.repeat(65)}` }))).toBeNull()
    expect(parse(envelope({ credentialId: 'has space' }))).toBeNull()
    expect(parse(envelope({ credentialId: 'x'.repeat(65) }))).toBeNull()
  })

  it('多带任何一个键都整条丢弃（包括别的结果里合法的 requestId、publicKey、host）', () => {
    for (const extra of [{ requestId: 'sr_abcdefgh12' }, { publicKey: 'ssh-ed25519 AAAA' }, { host: 'example.com' }, { port: 22 }, { username: 'root' }, { name: '凭据名称' }, { value: 'secret' }]) {
      expect(parse(envelope(extra))).toBeNull()
    }
  })

  it('通道号、版本不对也丢弃', () => {
    expect(parse({ ...envelope(), ch: 'other' })).toBeNull()
    expect(parse({ ...envelope(), v: 2 })).toBeNull()
  })
})

describe('旧结果集合', () => {
  it('不含 bound（bound 只由运维绑定框显式放行）', () => {
    expect(LEGACY_OUTCOMES).not.toContain('bound')
    expect(LEGACY_OUTCOMES).toEqual(['delivered', 'saved', 'saved_unused', 'declined', 'updated', 'deleted'])
  })

  it('其它结果的解析保持不变：saved 带 credentialId、requestId 照旧', () => {
    expect(parse({ v: 1, ch: CH, type: 'result', outcome: 'saved', credentialId: 'c_1' })).toEqual({ type: 'result', outcome: 'saved', credentialId: 'c_1' })
    expect(parse({ v: 1, ch: CH, type: 'result', outcome: 'delivered', requestId: 'sr_abcdefgh12' })).toEqual({ type: 'result', outcome: 'delivered', requestId: 'sr_abcdefgh12' })
    expect(parse({ v: 1, ch: CH, type: 'result', outcome: 'nope' })).toBeNull()
  })
})
