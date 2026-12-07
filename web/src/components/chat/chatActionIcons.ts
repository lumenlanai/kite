// 动作行与「在跑」行共用的图标：同一种动作在跑与做完之后用同一枚图标，并入时图标不换。
import type { ActionKind } from './chatTypes'

export const ACTION_ICON: Record<ActionKind, string> = {
  command: '/icons/chat/terminal.svg',
  read: '/icons/chat/eye.svg',
  edit: '/icons/chat/pencil.svg',
  write: '/icons/chat/file-plus.svg',
  delete: '/icons/chat/trash.svg',
  search: '/icons/chat/search.svg',
  image: '/icons/wb/image.svg',
  web: '/icons/chat/globe.svg',
  mcp: '/icons/chat/plug.svg',
  agent: '/icons/wb/agent.svg',
  todo: '/icons/chat/list-check.svg',
  other: '/icons/chat/plug.svg',
}
