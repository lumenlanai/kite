import type { RouteLocationNormalized } from 'vue-router'
import { config } from '../../api/config'
import { soloNeedsSetup } from './auth'

/**
 * 还没设置管理员：任何地址都先到初始化页；设置过了，初始化页永久关闭，再访问就去登录页。
 * 演示模式不判（各页直接按地址打开）。
 */
export function soloSetupGuard(to: RouteLocationNormalized) {
  if (config.mock) return true
  if (soloNeedsSetup()) return to.name === 'solo-setup' ? true : { name: 'solo-setup' }
  return to.name === 'solo-setup' ? { name: 'login' } : true
}
