// 终端菜单的帧类型（对齐 Go wire/term_menu.go），经 events.ts 再导出。

/** 菜单 style：'numbered'=编号菜单（按数字跳选）；'arrow'=箭头高亮菜单（按方向键移动高亮）。对齐 Go TermMenuStyle*。 */
export type TermMenuStyle = 'numbered' | 'arrow'

/** 探测到的一个菜单项。index=0 基序号；key=可直接按下跳选的字符（编号菜单 '1'..'9'，箭头菜单为 ''）；label=去 ANSI 文案。 */
export interface TermMenuOption {
  index: number
  key?: string
  label: string
  /** free_text=自己填写的一行（答时要带 text）；chat=聊聊这个问题；submit=多选的提交行。普通项没有。 */
  kind?: 'free_text' | 'chat' | 'submit'
  /** 多选里此刻是否已勾上。 */
  checked?: boolean
  /** 扩大后续权限的项（「以后不再询问」这类）。 */
  widens?: boolean
}

/**
 * daemon 旁路探测到的真 TUI 结构化菜单（daemon→relay→web，只直播不落库）。
 * options 为空 = 菜单消失，web 清 chips。menuId 回选时带回，daemon 注入前重探校验（stale guard）。
 */
export interface TermMenu {
  sessionId: string
  menuId: string
  style: TermMenuStyle
  prompt?: string
  options: TermMenuOption[]
  highlightIndex: number
  /** 多选题：答的时候带 picks，不逐项点选。 */
  multi?: boolean
  /** 命令审批框的标记；普通提问与其他菜单没有。 */
  approval?: { risk: 'normal' | 'high' | 'unknown'; ownerOnly: boolean; denyIndex?: number }
  /** 同一框在对话里那张确认卡的编号；电脑端对得上记录时才带。 */
  convMenuId?: string
}
