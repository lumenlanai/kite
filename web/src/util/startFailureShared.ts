// 新建会话没开成时两版都会收到的码：核心按码说同一句话（团队插件挂了开会话失败的挂点时先由它说，
// 团队专属的码与管理员去处只在插件里）。话沿用团队版那几条，公网版与团队版逐字相同。
import { t, type MessageKey } from '../i18n'

const SHARED: Record<string, MessageKey> = {
  container_start_failed: 'team.err.container_start_failed',
  invalid_arguments: 'team.err.invalid_arguments',
  tier_not_configured: 'team.err.tier_not_configured',
  tier_option_unavailable: 'team.start.tier_option_unavailable',
  user_identity_required: 'team.err.user_identity_required',
}

/** 这个码两版共用的那句话；不归这里的码返回空串（调用方接着按自己的规则说）。 */
export function sharedStartText(code: string | undefined): string {
  // 只认表里自己的键：constructor / toString 这类从对象原型继承来的名字不算。
  const key = code && Object.prototype.hasOwnProperty.call(SHARED, code) ? SHARED[code] : undefined
  return key ? t(key) : ''
}
