// vitest 全局 setup。
//
// 为什么需要它： 给 i18n 加了浏览器语言自动识别（首访无 localStorage 时按 navigator.languages 定
// locale）。而 happy-dom 默认 navigator.language = 'en-US' —— 于是整套断言中文文案的既有测试会集体
// 变英文（落地时实测 112 条红）。
//
// 这里把测试环境显式钉成中文浏览器，而不是往 localStorage 塞 'kite.lang'：
//   · 钉 navigator = 「模拟一台中文机器」，走的是产品真实的**自动识别**路径；
//   · 塞 localStorage = 「假装用户手动选过」，会绕过自动识别、把它挡在测试之外，反而掩盖问题。
// 需要验证英文/其它语言识别的用例，自行 vi.stubGlobal('navigator', …) + resetModules 重载 i18n 覆写即可。
Object.defineProperty(navigator, 'languages', { value: ['zh-CN', 'zh'], configurable: true })
Object.defineProperty(navigator, 'language', { value: 'zh-CN', configurable: true })

// 机群快照带来的智能体显示名：每个用例开始前放一份 relay 现在下发的 DeepSeek 显示名，
// 密钥文案才取得到名字；需要「没收到」或换别家的用例自行 resetAgentDisplays / setAgentDisplays。
import { beforeEach } from 'vitest'
import { resetAgentDisplays, setAgentDisplays } from '../util/agentDisplay'
beforeEach(() => {
  resetAgentDisplays()
  setAgentDisplays([{ name: 'deepseek', display: 'DeepSeek Harness' }])
})
