// 文件夹请求（目录选择器、文件抽屉）被拒或出错时说的话：relay 只回稳定码，界面按码说自己语言的一句。
export const folderErrMessages = {
  zh: {
    dirMachineUnavailable: '这台电脑暂时连不上，稍后再试',
    dirUnknown: '这个位置暂时打不开',
    filesMachineUnavailable: '这台电脑暂时连不上，稍后再试',
    filesNotAuthorized: '没有权限打开这个位置',
    filesBadPath: '这个位置打不开',
    filesUnknown: '这个位置暂时打不开',
  },
  en: {
    dirMachineUnavailable: "This computer can't be reached right now. Try again shortly.",
    dirUnknown: "This location can't be opened right now.",
    filesMachineUnavailable: "This computer can't be reached right now. Try again shortly.",
    filesNotAuthorized: "You don't have access to this location.",
    filesBadPath: "This location can't be opened.",
    filesUnknown: "This location can't be opened right now.",
  },
} as const

export type FolderErrKey = keyof (typeof folderErrMessages)['zh']
