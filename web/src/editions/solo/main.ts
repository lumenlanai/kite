import { startKite } from '../../kite-core/start'
import { soloAuthProvider } from './auth'
import { soloPlugin } from './plugin'

// 个人版的入口：核心加个人版插件；登录是自建 relay 上的管理员登录，不用平台账号。
export function start(): Promise<void> {
  return startKite({ auth: soloAuthProvider, plugins: [soloPlugin] })
}
