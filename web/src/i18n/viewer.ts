// 全屏查看浮层（看大图）与外部链接确认框。只写用户看得见的事实。
export const viewerZh = {
  'viewer.imageLoading': '正在加载图片',
  'viewer.imageFailed': '这张图片打不开',
  'viewer.position': '第 {i} 张，共 {n} 张',
  'linkGate.title': '打开外部链接',
  'linkGate.hint': '这个网址不属于本站，确认是你要去的地方再打开。',
  'linkGate.open': '打开',
  'linkGate.copy': '复制链接',
  'linkGate.copied': '已复制',
  'linkGate.copyFailed': '没能复制，可以手动选中上面的地址',
} as const

export const viewerEn: Record<keyof typeof viewerZh, string> = {
  'viewer.imageLoading': 'Loading image',
  'viewer.imageFailed': "This image can't be opened",
  'viewer.position': '{i} of {n}',
  'linkGate.title': 'Open external link',
  'linkGate.hint': "This address isn't part of this site. Make sure it's where you want to go.",
  'linkGate.open': 'Open',
  'linkGate.copy': 'Copy link',
  'linkGate.copied': 'Copied',
  'linkGate.copyFailed': "Couldn't copy. You can select the address above",
}
