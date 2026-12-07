// @vitest-environment jsdom
// markdown-it 实例整页共用（XKW6 性能优化 3）：对话页滚动时每挂一行正文就挂一个渲染器，
// 实例（连同链接识别规则的编译）不能跟着每个渲染器重建。这里数构造次数。
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { installTestAuth } from '../test/auth.fixture'

import { mount } from '@vue/test-utils'

const built = vi.hoisted(() => ({ n: 0 }))
vi.mock('markdown-it', async (importOriginal) => {
  const mod = await importOriginal<typeof import('markdown-it')>()
  const Real = mod.default
  class Counting extends Real {
    constructor(...args: ConstructorParameters<typeof Real>) {
      super(...args)
      built.n++
    }
  }
  return { ...mod, default: Counting }
})

beforeEach(() => installTestAuth('tok', 'account.example.com'))

describe('markdown-it 实例', () => {
  it('同一种写法渲染 100 次只构造 1 个实例', async () => {
    const { default: MarkdownRenderer } = await import('./MarkdownRenderer.vue')
    for (let i = 0; i < 100; i++) {
      const w = mount(MarkdownRenderer, { props: { text: `第 ${i} 条，见 https://example.com/${i}` } })
      expect(w.find('a').exists()).toBe(true)
      w.unmount()
    }
    expect(built.n).toBe(1)
  })
})
