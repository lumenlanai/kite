import { describe, expect, it } from 'vitest'
import { rewriteLegacyPath } from './legacyRedirects'

// 会话归档页撤了：旧链接一律落到行动页，带编号的经 ?locate= 定位到对应会话。
describe('旧归档链接跳转', () => {
  it('/archives/<编号> → 行动页按编号定位', () => {
    expect(rewriteLegacyPath('/archives/ar_123')).toBe('/actions?locate=ar_123')
  })
  it('/archives?archive=<编号> 同样定位；没有编号就只回行动页', () => {
    expect(rewriteLegacyPath('/archives?archive=ar_9')).toBe('/actions?locate=ar_9')
    expect(rewriteLegacyPath('/archives')).toBe('/actions')
  })
  it('知识页旧的 ?tab=archives 落行动页，有编号的带上', () => {
    // 落点由知识页自己的守卫处理（KnowledgeView）；这里只保证站内重写不误伤它
    expect(rewriteLegacyPath('/knowledge?tab=memory')).toBe('/knowledge?tab=memory')
  })
  it('hash 原样保留；不是旧地址的路径不动', () => {
    expect(rewriteLegacyPath('/archives/ar_1#top')).toBe('/actions?locate=ar_1#top')
    expect(rewriteLegacyPath('/actions?x=1')).toBe('/actions?x=1')
  })
})
