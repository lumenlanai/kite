import { afterEach, expect, it } from 'vitest'
import { dsrFailureView } from './dsrFailure'
import { setLocale } from '../i18n'
import type { TurnFailure } from '../wire/events'

afterEach(() => setLocale('zh'))

// 账号用不了所选模型：失败卡里的模型写显示名。DeepSeek 的取值是 ["供应方","模型"] 数组写法，不能摆给用户。
it('失败卡里的模型：有名字表写名字表里的显示名；没有名字表也不露数组写法，只留模型那一段', () => {
  const raw = '["deepseek-official","deepseek-v4-pro"]'
  const failure: TurnFailure = { code: 400, message: 'raw', model: raw }
  const labels = { [raw]: 'DeepSeek V4 Pro' }
  expect(dsrFailureView('model_not_available_for_account', 'zh', failure, labels).reason).toBe('这个账号用不了 DeepSeek V4 Pro，换一个模型，或检查账号的订阅')
  expect(dsrFailureView('model_not_available_for_account', 'en', failure, labels).reason).toBe("This account can't use DeepSeek V4 Pro. Pick another model or check the account's subscription")
  expect(dsrFailureView('model_not_available_for_account', 'zh', failure).reason).toBe('这个账号用不了 deepseek-v4-pro，换一个模型，或检查账号的订阅')
})
