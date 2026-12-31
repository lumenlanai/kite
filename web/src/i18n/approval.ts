// 「同意才执行」的决定在答复之后的结局（DK1 §E1）。relay 只回结局码，这里按码查文案；不认识的码落「执行时出了问题」。
export const approvalZh = {
  // 审计页里手机上确认的说法，按结局分三句。
  'audit.event.decision.confirm': '在手机上确认了一项操作',
  'audit.event.decision.confirm.denied': '手机上的确认没有通过',
  'audit.event.decision.confirm.failed': '手机上已确认，操作没有办成',
  // 临时接入转常设的确认框。
  'authz.manage.promoteTitle': '转为常设授权？',
  'authz.manage.promoteScope': '前一台的智能体可以在后一台上执行命令、委派任务，整台开放',
  'authz.manage.promoteTerm': '长期有效，直到你撤销',
  'authz.manage.unknownMachine': '一台电脑',
  'approval.applied': '已同意，已生效',
  'approval.failed': '已同意，但没能执行：{reason}',
  'approval.missing': '已同意，但这个请求已经失效，没能执行。请让它重新发起。',
  'approval.retry': '重试',
  'approval.dismiss': '知道了',
  'approval.reason.offline': '那台电脑现在不在线',
  'approval.reason.generic': '执行时出了问题',
  'approval.err.notRetryable': '这次没法重试，请让它重新发起。',
  'approval.err.retryFailed': '没能重试，请稍后再试',
}
export const approvalEn: Record<keyof typeof approvalZh, string> = {
  'audit.event.decision.confirm': 'Confirmed an operation on your phone',
  'audit.event.decision.confirm.denied': 'A confirmation on your phone did not go through',
  'audit.event.decision.confirm.failed': 'Confirmed on your phone, but the operation did not complete',
  'authz.manage.promoteTitle': 'Make this grant standing?',
  'authz.manage.promoteScope': 'Agents on the first computer can run commands and delegate tasks on the second, with the entire machine open',
  'authz.manage.promoteTerm': 'Lasts until you revoke it',
  'authz.manage.unknownMachine': 'A computer',
  'approval.applied': 'Approved and applied',
  'approval.failed': "Approved, but it couldn't be carried out: {reason}",
  'approval.missing': "Approved, but this request had expired and wasn't carried out. Ask for it again.",
  'approval.retry': 'Retry',
  'approval.dismiss': 'Got it',
  'approval.reason.offline': 'That computer is offline',
  'approval.reason.generic': 'Something went wrong while carrying it out',
  'approval.err.notRetryable': "This can't be retried. Ask for it again.",
  'approval.err.retryFailed': "Couldn't retry. Please try again in a moment",
}
