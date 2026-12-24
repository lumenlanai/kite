// @vitest-environment happy-dom
import { mount, type VueWrapper } from '@vue/test-utils'
import { afterEach, beforeEach, expect, it } from 'vitest'
import AgentMark from './AgentMark.vue'
import source from './AgentMark.vue?raw'
import sprite from '../../assets/agent-motion/claude-bloom.svg?raw'
import type { AgentWorkStatus } from '../../stores/agentWork'
import type { Session } from '../../wire/view'

// 组件用例默认不处理 SFC 样式，计算样式读不到。把组件的样式块原样装进文档再挂载，
// 这样断言的是真实 CSS：金框一旦被加回来，box-shadow / background 立刻有值。
const css = source.slice(source.indexOf('<style scoped>') + '<style scoped>'.length, source.lastIndexOf('</style>'))
// 只取「等你」相关规则：描边、底色与外环都不该再出现在这些规则里。
const waitingCss = [...css.matchAll(/([^{}]+)\{([^{}]*)\}/g)]
  .filter(([, selector]) => selector!.includes("[data-status='waiting']"))
  .map(([rule]) => rule)
  .join('\n')

let wrappers: VueWrapper[] = []
function mark(status: AgentWorkStatus) {
  const w = mount(AgentMark, {
    attachTo: document.body,
    props: { session: { id: 's1', vendor: 'claude-code' } as Session, status },
  })
  wrappers.push(w)
  return w.find('[data-testid="agent-mark"]')
}

beforeEach(() => {
  const style = document.createElement('style')
  style.dataset.test = 'agent-mark-style'
  style.textContent = css
  document.head.append(style)
})
afterEach(() => {
  wrappers.forEach((w) => w.unmount())
  wrappers = []
  document.querySelectorAll('style[data-test="agent-mark-style"]').forEach((el) => el.remove())
})

it('等你态不再给图标套金框，只保留敲门动作', () => {
  const waiting = mark('waiting')
  const box = getComputedStyle(waiting.element)
  // 无描边、无浅金底：描边与底色都回到未设置状态（空串或 none / 透明）。
  expect(['', 'none']).toContain(box.boxShadow)
  expect(['', 'none', 'transparent', 'rgba(0, 0, 0, 0)']).toContain(box.backgroundColor)
  // 敲门的小动作保留：等你规则仍在给 .lg 挂 km-knock。
  expect(waitingCss).toMatch(/\.lg[^{]*\{[^}]*animation:\s*km-knock/)
  // 等你规则里不再有外扩金环（::after），km-ring 关键帧也已删除。
  expect(waitingCss).not.toMatch(/box-shadow|background|::after/)
  expect(css).not.toContain('km-ring')
  // 绽放收起（C-BL.2）：steps 逐帧换雪碧图；引用 svg 文件；所有循环动作只在工作中生效，后台在跑时 logo 静止。
  const rule = css.match(/([^{}]*\.bl)\s*\{[^}]*animation:\s*km-bloom 1\.2s steps\(1, end\)[^}]*\}/)!
  expect(rule[1]).toMatch(/\[data-status='working'\][^,]*\[data-mo='bloom'\]/)
  expect(css.match(/animation:[^;]*km-bloom/g)).toHaveLength(1)
  expect(css).toMatch(/\.bl\s*\{[^}]*url\('\.\.\/\.\.\/assets\/agent-motion\/claude-bloom\.svg'\)/)
  expect(sprite.match(/<g /g)).toHaveLength(6)
  expect(css.match(/\[data-status='working'\][^{}]*\[data-mo='\w+'\] \.\w+\s*\{[^}]*animation:/g)).toHaveLength(6)
  expect(css).not.toContain("[data-status='background']")
})

it('等你态与工作中态同尺寸，去掉金框不改变图标占位', () => {
  const waiting = getComputedStyle(mark('waiting').element)
  const working = getComputedStyle(mark('working').element)
  expect([waiting.width, waiting.height]).toEqual(['14px', '14px'])
  expect([waiting.width, waiting.height]).toEqual([working.width, working.height])
})
