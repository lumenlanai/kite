// 先求值 lib/devEdition（开发时把 ?edition= 写进页面），再载入各版入口清单：各版入口引入的模块可能在
// 模块顶层读页面上的版本，必须排在它后面（见 editionEntries.ts）。
import './lib/devEdition'
import { editionEntry } from './editionEntries'
import { currentEdition, defaultEdition } from './lib/edition'

// 视觉来源：kite L1 设计系统（牵线母题 / 长空青 / 思源黑体 / 全角文案）。
import './styles/kite.css'
import './styles/deck.css'
import './styles/workbench.css'
import './styles/sessionPolish.css'
import './styles/statusMotion.css'
import './styles/statusRing.css'
import './styles/convFrame.css'

// 按部署写进页面的版本（开发时由 ?edition= 切换）选入口；这份代码里没有那一版时，按缺省版本启动，
// 并把页面上的版本改成缺省版本，之后各处读到的版本都与启动的那一版一致。
let start = editionEntry(currentEdition())
if (!start) {
  const edition = defaultEdition()
  window.__KITE_RUNTIME__ = { ...window.__KITE_RUNTIME__, edition }
  start = editionEntry(edition)
}
void start?.()
