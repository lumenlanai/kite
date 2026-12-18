// 电脑更新原因（版本太旧时机器卡的副行）与文件面板刷新失败的浮层提示。
// 只写用户看得见的事实。
export const machineFilesZh = {
  'dev.update.minVersion.updating': '版本太旧，正在自动更新到 {target}',
  'dev.update.minVersion.preparing': '版本太旧，正在准备自动更新',
  'dev.update.minVersion.cannotSelf': '版本太旧，这台电脑没法自动更新，请在这台电脑上重新安装最新版',
  'dev.update.minVersion.failed': '版本太旧，自动更新到 {target} 没成功，请在这台电脑上重新安装最新版',
  'files.refreshFailed': '没能刷新，先显示上次的内容',
  'files.retry': '重试',
}

export const machineFilesEn: Record<keyof typeof machineFilesZh, string> = {
  'dev.update.minVersion.updating': 'Too old to use. Updating to {target} automatically',
  'dev.update.minVersion.preparing': 'Too old to use. Getting ready to update automatically',
  'dev.update.minVersion.cannotSelf': "Too old to use, and this computer can't update itself. Reinstall the latest version on it",
  'dev.update.minVersion.failed': "Too old to use, and updating to {target} didn't work. Reinstall the latest version on it",
  'files.refreshFailed': "Couldn't refresh. Showing what was here last time",
  'files.retry': 'Retry',
}
