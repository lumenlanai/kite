import { ref } from 'vue'

// 对话页右栏的页签与收起记忆（P-32）。键名换了前缀（kite.conv.*），旧会话页的记忆（kite.session.*）
// 只在新键还没有值时迁一次。读写都包 try/catch：隐私模式下只是记不住，不影响使用。
// 状态放在模块里共用：对话页与（尚未下线的）旧会话页看的是同一份，收起一边另一边跟着收。
export type AsideTab = 'session' | 'files'

const TAB_KEY = 'kite.conv.asideTab'
const COLLAPSE_KEY = 'kite.conv.asideCollapsed'
const DEFAULT_COLLAPSE_MAX = 1600
const OLD_TAB_KEY = 'kite.session.asideTab'
const OLD_COLLAPSE_KEY = 'kite.session.asideCollapsed'

function read(key: string): string | null {
  try {
    return localStorage.getItem(key)
  } catch {
    return null
  }
}
function write(key: string, value: string) {
  try {
    localStorage.setItem(key, value)
  } catch {
    /* 存储不可用：仅本次打开生效 */
  }
}

function loadTab(): AsideTab {
  const own = read(TAB_KEY)
  if (own === 'files' || own === 'session') return own
  const old = read(OLD_TAB_KEY)
  if (old === 'files' || old === 'session') {
    write(TAB_KEY, old)
    return old
  }
  // 没选过：文件夹默认展开（S2-6）。
  return 'files'
}
function loadCollapsed(): boolean {
  const own = read(COLLAPSE_KEY)
  if (own === '1' || own === '0') return own === '1'
  const old = read(OLD_COLLAPSE_KEY)
  if (old === '1' || old === '0') {
    write(COLLAPSE_KEY, old)
    return old === '1'
  }
  // 没选过：够宽的屏幕默认展开；1600 及以下先收成窄条，把宽度让给终端（一点就展开，选择会记住）。
  // 窄屏展开时右栏是盖在终端上的浮层，默认更不该盖住它。
  const w = typeof window === 'undefined' ? 0 : window.innerWidth
  return w > 0 && w <= DEFAULT_COLLAPSE_MAX
}

const asideTab = ref<AsideTab>('files')
const asideCollapsed = ref(false)

/** 重新读本机记忆（每次挂载右栏时调用，保证拿到的是最新值）。 */
export function reloadAsideState() {
  asideTab.value = loadTab()
  asideCollapsed.value = loadCollapsed()
}
reloadAsideState()

function setAsideTab(tab: AsideTab) {
  asideTab.value = tab
  if (asideCollapsed.value) {
    // 收起态下点页签图标 = 展开并切过去；这是用户自己点的，展开也要记住。
    asideCollapsed.value = false
    write(COLLAPSE_KEY, '0')
  }
  write(TAB_KEY, tab)
}

function toggleAsideCollapsed() {
  asideCollapsed.value = !asideCollapsed.value
  write(COLLAPSE_KEY, asideCollapsed.value ? '1' : '0')
}

/** 一次性意图（从别处深链进来要看文件）：直接改状态，不写进本机偏好。 */
function showAsideFiles() {
  asideTab.value = 'files'
  asideCollapsed.value = false
}

export function useAsideState() {
  return { asideTab, asideCollapsed, setAsideTab, toggleAsideCollapsed, showAsideFiles, reloadAsideState }
}
