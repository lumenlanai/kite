// 删电脑时勾选「同时清除」之后的两处文案：删机完成弹框里「去哪里确认」的那一行，以及「等你决定」里的清除卡。
// 只写用户看得见的事实，不出现接口名、状态码与内部字段；失败按码查话，认不得的码走兜底句。
export const storageCardZh = {
  // 已移除弹框（有要确认的清除时才显示）
  'fleet.remove.purgePending': '还差一步：请在「等你决定」里确认清除这台电脑的 {n} 条历史归档，{time} 前有效。',
  'fleet.remove.purgeOthers': '这台电脑上属于其他账号的 {n} 条归档，由他们各自确认。',
  'fleet.remove.purgeGo': '去确认',
  // 清除卡
  'storageCard.title': '永久清除 {n} 条历史归档',
  'storageCard.hint': '清除后无法恢复。',
  'storageCard.ackRefs': '其中可能有内容在别处被引用，仍然清除',
  'storageCard.confirm': '确认清除',
  'storageCard.reject': '不清除',
  'storageCard.deleting': '已确认，正在清除',
  'storageCard.recheck': '再看一次结果',
  'storageCard.done': '已清除',
  'storageCard.partial': '有 {k} 条没清掉',
  'storageCard.failed': '没能清除',
  'storageCard.rejected': '没有清除',
  'storageCard.expired': '已过期，没有清除',
  'storageCard.stale': '内容有变，没有清除',
  'storageCard.ack': '知道了',
  'storageCard.unverified': '有内容无法确认归属，没有清除',
  'storageCard.error': '清除没有完成，请稍后再试',
  'storageCard.recheckError': '暂时读不到结果，请稍后再试',
}

export const storageCardEn: Record<keyof typeof storageCardZh, string> = {
  'fleet.remove.purgePending': 'One more step: confirm deleting this machine’s {n} archives in Waiting on you before {time}.',
  'fleet.remove.purgeOthers': '{n} archives on this machine belong to other accounts. Those accounts confirm their own.',
  'fleet.remove.purgeGo': 'Review',
  'storageCard.title': 'Permanently delete {n} archives',
  'storageCard.hint': 'This can’t be undone.',
  'storageCard.ackRefs': 'Some of this may be used elsewhere. Delete anyway',
  'storageCard.confirm': 'Delete',
  'storageCard.reject': 'Keep',
  'storageCard.deleting': 'Deleting…',
  'storageCard.recheck': 'Check again',
  'storageCard.done': 'Deleted',
  'storageCard.partial': '{k} couldn’t be deleted',
  'storageCard.failed': 'Couldn’t delete',
  'storageCard.rejected': 'Not deleted',
  'storageCard.expired': 'Expired. Nothing was deleted.',
  'storageCard.stale': 'Things changed. Nothing was deleted.',
  'storageCard.ack': 'Got it',
  'storageCard.unverified': 'Some items couldn’t be verified and weren’t deleted',
  'storageCard.error': 'Couldn’t finish. Try again later.',
  'storageCard.recheckError': 'Couldn’t load the result. Try again later.',
}
