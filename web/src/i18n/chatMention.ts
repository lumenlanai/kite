// 对话输入框里「@ 提到电脑」的文案（中英）。只说用户看得见的事实，不出现编号与内部字段；英文里不混中文。
// 叫法按 scripts/naming/terms.json：中文「对话」↔ 英文 conversation。
export const chatMentionMessages = {
  zh: {
    placeholder: '回复，或输入 @ 提到一台电脑',
    popLabel: '提到一台电脑',
    offlineGroup: '离线 · 连上后才能提到',
    offlineFor: '离线 {t}',
    offlineShort: '离线',
    idle: '空闲',
    here: '这个对话在这台上',
    emptyFleet: '还没有连入的电脑',
    emptyFleetHint: '在「设备」页连入电脑后，就能在这里提到它。',
    allOffline: '现在没有在线的电脑',
    allOfflineHint: '离线的电脑要等它重新连上才能提到。',
    keys: '↑↓ 选择 · Tab 或回车插入 · Esc 收起',
  },
  en: {
    placeholder: 'Reply, or type @ to mention a computer',
    popLabel: 'Mention a computer',
    offlineGroup: 'Offline · available once it reconnects',
    offlineFor: 'Offline {t}',
    offlineShort: 'Offline',
    idle: 'Idle',
    here: 'This conversation runs here',
    emptyFleet: 'No computers connected yet',
    emptyFleetHint: 'Connect a computer on the Devices page to mention it here.',
    allOffline: 'No computers are online right now',
    allOfflineHint: 'An offline computer can be mentioned once it reconnects.',
    keys: '↑↓ to move · Tab or Enter to insert · Esc to close',
  },
}
