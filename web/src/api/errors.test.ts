import { describe, it, expect } from 'vitest'
import { humanizeError } from './errors'

// 后端裸错误码「人话化」：撤销分享曾把 step_up_required 直接漏进横幅——集中经 humanizeError 出消息。
describe('humanizeError', () => {
  it('已知裸码 step_up_required → 用户语言（不泄露码、不回落 fallback）', () => {
    const out = humanizeError('step_up_required', '撤销分享失败')
    expect(out).not.toBe('step_up_required')
    expect(out).not.toBe('撤销分享失败')
    expect(out).toContain('验证')
  })

  it('整个 JSON body {"error":"step_up_required"} 也被解析并映射（flavor B）', () => {
    const out = humanizeError('{"error":"step_up_required"}', '失败')
    expect(out).not.toContain('step_up_required')
    expect(out).toContain('验证')
  })

  it('unauthorized / forbidden → 用户语言', () => {
    expect(humanizeError('unauthorized', 'x')).toContain('登录')
    expect(humanizeError('forbidden', 'x')).toContain('权限')
  })

  it.each([
    ['host_carrier_required', '派活分档'],
    ['host_carrier_conflict', '二选一'],
    ['confirmation_expired', '已过期'],
    ['confirmation_not_found', '找不到'],
    ['web_entry_restricted', '请重新登录后办理'],
  ])('应用发起一场会话的新码 %s → 说人话，不泄露码', (code, word) => {
    const out = humanizeError(`{"error":"${code}"}`, '操作失败')
    expect(out).toContain(word)
    expect(out).not.toContain(code)
  })

  it('待授权已被另一端处理或已过期 → 说清楚，不泄露机器码', () => {
    const out = humanizeError('{"error":"authz_not_pending"}', '放行失败')
    expect(out).toBe('这条请求已经处理过了，或者已经过期')
    expect(out).not.toContain('authz_not_pending')
  })

  it('已是中文句子 → 原样透出（配额等文案不被吞）', () => {
    expect(humanizeError('已达机器接入上限（最多 3 台）', 'fb')).toBe('已达机器接入上限（最多 3 台）')
  })

  it('JSON body 里的 error 是中文句子 → 原样透出', () => {
    expect(humanizeError('{"error":"该机器已被其他用户接入"}', 'fb')).toBe('该机器已被其他用户接入')
  })

  it('未知裸码 → 不把码泄露给用户，回落 fallback', () => {
    expect(humanizeError('some_unknown_code', '操作失败')).toBe('操作失败')
  })

  it('空 / null / undefined → fallback', () => {
    expect(humanizeError('', 'fb')).toBe('fb')
    expect(humanizeError(null, 'fb')).toBe('fb')
    expect(humanizeError(undefined, 'fb')).toBe('fb')
  })

  it('非 JSON 纯文本（非裸码）→ 原样透出', () => {
    expect(humanizeError('无权限或机器离线', 'fb')).toBe('无权限或机器离线')
  })
})

it('does not show a dotted notification failure code to the user', () => {
 expect(humanizeError('notify.unavailable','fallback')).toContain('稍后')
 expect(humanizeError('notify.unknown','fallback')).toBe('fallback')
})

it('explains audit window and read limits without exposing codes', () => {
  expect(humanizeError('audit_read_limit_exceeded', 'fallback')).toContain('缩小时间范围')
  expect(humanizeError('audit_window_out_of_range', 'fallback')).toContain('31')
})


it('explains binding failures without exposing internal codes', () => {
  expect(humanizeError('binding_project_not_found', 'fallback')).toContain('刷新')
  expect(humanizeError('action_binding_invalid', 'fallback')).toContain('暂时无法读取')
})


it('distinguishes a deleted criterion from an absent session reference', () => {
  expect(humanizeError('criterion_ref_missing', 'fallback')).toContain('判据已不存在')
  expect(humanizeError('criterion_ref_not_found', 'fallback')).toContain('引用已不在会话中')
})


it('explains an invalid handoff destination without member terminology', () => {
  expect(humanizeError('criterion_handoff_target_invalid', 'fallback')).toContain('转交目标不存在')
})

it('says why a criterion edit was rejected instead of a generic failure', () => {
  expect(humanizeError('criterion_title_required', 'fallback')).toContain('不能为空')
  expect(humanizeError('criterion_title_too_long', 'fallback')).toContain('120')
  expect(humanizeError('criterion_detail_too_long', 'fallback')).toContain('1000')
})
