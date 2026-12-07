import { describe, expect, it } from 'vitest'
import { parseToolField, toolFieldOptionKey } from './toolField'

const PROMPT = 'Allow download from https://example.com/test?\n\norigin: https://example.com'

describe('Codex 工具授权面板', () => {
  it('认出下载授权：网址与来源原样取出，题面末尾的问号不算网址', () => {
    expect(parseToolField(PROMPT)).toEqual({ url: 'https://example.com/test', origin: 'https://example.com' })
    expect(parseToolField(`Field 1/1\n${PROMPT}`)).toEqual({ url: 'https://example.com/test', origin: 'https://example.com' })
  })
  it('没有来源行也认；认不全的保持原文（返回 null）', () => {
    expect(parseToolField('Allow download from https://a.test/x?')).toEqual({ url: 'https://a.test/x' })
    expect(parseToolField('Run this command?')).toBeNull()
    expect(parseToolField('')).toBeNull()
    expect(parseToolField(undefined)).toBeNull()
  })
  it('四个选项按原文认', () => {
    expect(['Allow', 'Allow for this session', 'Always allow', 'Cancel'].map(toolFieldOptionKey)).toEqual([
      'toolFieldAllowOnce', 'toolFieldAllowSession', 'toolFieldAllowAlways', 'toolFieldDeny',
    ])
    expect(toolFieldOptionKey('Yes')).toBeUndefined()
  })
})
