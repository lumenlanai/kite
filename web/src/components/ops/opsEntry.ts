// 运维是自带的应用（/apps/ops）：入口随应用出现在顶栏，显示与顺序是账号偏好；旧 /ops 地址由 router/legacyRedirects.ts 接过去。
import type { OpsPolicy } from '../../wire/events'

export const OPS_PATH = '/apps/ops'
/** 添加服务时「允许智能体做什么」的默认档位：只读、写入直接执行，其余先问。 */
export const OPS_DEFAULT_POLICY = (): OpsPolicy => ({ read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' })
