import { decisionsHook } from '@lumenlanai/kite-web/hooks'
import type { DecisionView } from '../wire/events'
import { permissionAskOf } from './chatPermission'
import { isAdminOpDecision } from './adminOpDecision'
import { flowCardOf } from './flowCard'
import { sessionTreeLabel } from './format'
import { t } from '../i18n'

/**
 * 这张等你决定的卡该怎么画：ask = 普通提问（含老 relay 不带 kind 的）；criteria_change = 主持申请修改达成条件；
 * release = 智能体请你确认发布 / 退回（卡上只能去发布页或不用了）；
 * secret = 智能体请你粘贴一个密钥（卡上只把人带去粘贴，粘贴本身只在密钥保管应用的嵌入框里）；
 * action_ask = 托管行动里领队 / 执行体 / 云鸢自己在等你答复的提问（卡上直接答，与行动中心同一段结清）；
 * workflow = 受控工作流行动停下来等你的那一步（批计划 / 回答领队 / 继续或终止，与行动页同一条回应接口）；
 * storage_cleanup = 智能体想清理一批文件，卡上列出文件、合计与引用，确认前什么都不会动（只有本人能确认）；
 * machine_identity = 智能体预览出来、等你本人确认的「移除离线电脑」或「合并到新电脑」，卡上列出受影响的条数，确认前什么都不会动；
 * mcp_change / skill_change = 智能体预览出来、等你本人确认的「MCP 服务变更」「Skill 变更」（卡上列出变更详情，确认前什么都不会动）；
 * agent_key = 智能体请你填写 / 更换、或停止使用 DeepSeek 密钥（填写卡里直接是填写表单；停止卡点一下就停，没有第二次确认）；
 * access = 智能体请求控制另一台电脑、或请求在另一台电脑上执行一项操作（卡上按钮直接调原来的授权接口）；
 * acceptance_plan = 验收应用待你确认的验收方案（卡上勾红线后「按这份验」或「不同意」，只有本人在网页上能答）；
 * create_confirm = 创作里等你本人确认的一件事（按钮写明价格或删除哪件作品，「确认 / 不用了」，只有本人在网页上能答）；
 * server_access = 智能体想在你的某台云服务器上执行命令、等你答复（卡上「允许 30 分钟 / 只允许这一次 / 拒绝」，答一次只生效一次）；
 * ops_switch = 运营开关的改动（卡上「确认 / 取消」，确认后才生效）；
 * dossier_expand = 主持请你决定是否加大会话档案（卡上列出用量与占用最多的文件，「先清理 / 加大到 X」，只有本人能答）；
 * machine_quota = 一台电脑因名额已满（或会员到期）没能接入（卡上「管理电脑 / 升级套餐 / 忽略」；提示不是授权，点哪个都不会让它接入）；
 * secret_mode = 一个对话当前的权限模式不能接收存好的密钥（卡上列出可换的模式，换模式会停掉它正在做的这一步，只有本人能答）；
 * permission_switch = 智能体申请给一个对话换权限（卡上写明现在的档、要换成的档与后果，只有本人在网页上能答，答复带回卡上那份的编号）；
 * ops_call = 运维服务上的一件事（卡号 mx_）：等你（团队：管理员）确认会花钱 / 删除 / 没标级别的调用、请你去连接一家服务、或开机后没接入的服务器等你选释放或再等；
 * flow_run = 一次发布或验收环境在等你：确认开始、继续到下一步、或退回（卡号 fr_，内容在 context 里，只有本人在网页上能答）；
 * bot_result = 自动化这次运行的结果（卡号 bk_，只读：摘要 + 「知道了」，答复没有任何副作用）；
 * custom_agent =智能体提议在某台电脑上添加或删除一个自定义智能体（卡上逐字列出名称与启动命令，只有本人在网页上能答）；
 * admin_op = 账号运营发来、要你本人确认的事（网页自己合成，卡上只去确认页，见 util/adminOpDecision.ts）；
 * unknown = 这一版页面不认得的新种类——画一张中性的提示卡，不画问题为空的怪卡，也不给能误点的作答按钮。
 * （页面类 kind=view 走自己的卡，不会进到这里；万一进来也按 unknown 兜底。）
 */
export function decisionKindOf(d: Partial<DecisionView>): string {
  if (d.kind === undefined || d.kind === null || d.kind === 'ask') return 'ask'
  if (d.kind === 'criteria_change') return 'criteria_change'
  if (d.kind === 'release') return 'release'
  if (d.kind === 'secret') return 'secret'
  if (d.kind === 'action_ask' && d.actionAsk) return 'action_ask'
  if (d.kind === 'workflow' && d.workflow?.runId) return 'workflow'
  if (d.kind === 'access' && d.access?.sourceId && (d.access.sub === 'attach' || d.access.sub === 'command' || d.access.sub === 'enroll' || (d.access.sub === 'admin' && d.access.admin?.runId))) return 'access'
  if (d.kind === 'storage_cleanup' && d.storageCleanup?.id) return 'storage_cleanup'
  if ((d.kind === 'machine_removal' && d.machineRemoval?.previewHash) || (d.kind === 'machine_merge' && d.machineMerge?.previewHash)) return 'machine_identity'
  if (d.kind === 'mcp_change' && d.mcpChange?.previewHash) return 'mcp_change'
  if (d.kind === 'skill_change' && d.skillChange?.previewHash) return 'skill_change'
  if ((d.kind === 'agent_key.fill' || d.kind === 'agent_key.stop') && d.agentKey?.id) return 'agent_key'
  if (d.kind === 'acceptance_plan' && d.acceptancePlan?.confirmationId) return 'acceptance_plan'
  if (d.kind === 'create_confirm' && d.createConfirm?.ref) return 'create_confirm'
  if (d.kind === 'server_access' && d.serverAccess?.serverName) return 'server_access'
  if (d.kind === 'ops_switch' && d.opsSwitch?.name === 'containerPlatform') return 'ops_switch'
  if (d.kind === 'custom_agent' && d.customAgent?.machineId) return 'custom_agent'
  if (d.kind === 'ops_call' && d.opsCall?.callId) return 'ops_call'
  if (flowCardOf(d)) return 'flow_run'
  if (d.kind === 'bot_result') return 'bot_result'
  if (d.kind === 'dossier_expand' && d.dossierExpand?.actionId) return 'dossier_expand'
  if (d.kind === 'machine_quota' && d.machineQuota) return 'machine_quota'
  if (d.kind === 'secret_mode' && d.secretMode?.sessionId) return 'secret_mode'
  if (permissionAskOf(d)) return 'permission_switch'
  if (isAdminOpDecision(d)) return 'admin_op'
  if (decisionsHook().extraCards?.[d.kind]?.matches(d)) return d.kind
  return 'unknown'
}

/**
 * 一张等你决定的卡是谁发起的：卡头「谁问你」与答复后的提示共用这一个叫法。
 * 会话发问时 relay 可能拿会话标题当名字（形如「claude · repo」）：与机群树同样去掉冗余的工具名前缀。
 * 没有发起人名字、但卡来自某个应用时，用应用的名称；应用也没有名称时说「应用」，不说成智能体。
 */
export function decisionAskerName(d: Pick<DecisionView, 'asker' | 'approval'> | undefined): string {
  const raw = d?.asker?.name?.trim()
  if (raw) return d?.asker.kind === 'session' ? sessionTreeLabel({ id: '', title: raw }) : raw
  const app = d?.approval?.app
  if (app) return app.title?.trim() || t('decision.fallbackApp')
  return t('decision.fallbackAsker')
}
