// 「同意才执行」的决定在答复之后的结局（DK1 §E1）。relay 只回结局码，这里按码查文案；不认识的码落「执行时出了问题」。
export const approvalZh = {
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
