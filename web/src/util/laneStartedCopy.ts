import { t } from '../i18n'

/** 「分路开启」通知：事实在载荷里，标题和正文按当前界面语言现拼；载荷不全时返回 null，沿用服务端存的文字。 */
export function laneStartedNotice(payload: Record<string, unknown> | undefined): { title: string; body: string } | null {
  if (payload?.noticeKind !== 'lane_started') return null
  const text = (k: string) => (typeof payload[k] === 'string' ? (payload[k] as string).trim() : '')
  const action = text('actionCodename')
  const lane = text('laneName')
  const agent = text('agentLabel')
  if (!action || !lane || !agent) return null
  const machine = text('machineLabel')
  return {
    title: t('laneStarted.title', { action }),
    body: machine ? t('laneStarted.body', { lane, machine, agent }) : t('laneStarted.bodyNoMachine', { lane, agent }),
  }
}
