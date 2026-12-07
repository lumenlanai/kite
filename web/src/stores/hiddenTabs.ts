import { defineStore } from 'pinia'
import { ref } from 'vue'

// 已隐藏的会话 tab：给会话 tab 一个轻量「× 关闭」入口——
// 只把该 tab 从顶栏隐藏（仅本地视图态），**绝不删数据 / 删历史 / 删归档**（删除是另一个重操作，走 DELETE）。
// 隐藏集 localStorage 持久化（同 termPrefs/dir.ts 范式，try/catch 静默降级）：刷新后已结束会话仍保持隐藏，
// 不再因 relay 快照里还带着它而重新冒回 tab 栏。从机器树 / 新建重新点选该会话时自动取消隐藏（重新出 tab）。
// 纯前端、不涉 relay/daemon 协议；localStorage 不可用（隐私模式等）时降级为仅本会话生效。
const HIDDEN_KEY = 'kite.hiddenTabs'

function load(): Set<string> {
  try {
    const raw = localStorage.getItem(HIDDEN_KEY)
    if (!raw) return new Set()
    const arr = JSON.parse(raw)
    // 坏数据（非数组 / 非字符串项）静默丢弃，绝不抛——只收字符串 id，回落空集。
    if (!Array.isArray(arr)) return new Set()
    return new Set(arr.filter((x): x is string => typeof x === 'string'))
  } catch {
    // 解析失败 / localStorage 不可用 → 空集（降级可用，不崩）。
    return new Set()
  }
}

function persist(ids: Set<string>) {
  try {
    localStorage.setItem(HIDDEN_KEY, JSON.stringify([...ids]))
  } catch {
    // 配额满 / 隐私模式 → 静默（本次会话仍生效，只是不持久）。
  }
}

export const useHiddenTabsStore = defineStore('hiddenTabs', () => {
  // reactive ref<Set>：增删都换新 Set 触发依赖（Set 原地 add/delete 不触发 Vue 响应）。
  const hidden = ref<Set<string>>(load())

  function isHidden(id: string | null | undefined): boolean {
    return !!id && hidden.value.has(id)
  }

  function hide(id: string) {
    if (!id || hidden.value.has(id)) return
    const next = new Set(hidden.value)
    next.add(id)
    hidden.value = next
    persist(next)
  }

  function unhide(id: string | null | undefined) {
    if (!id || !hidden.value.has(id)) return
    const next = new Set(hidden.value)
    next.delete(id)
    hidden.value = next
    persist(next)
  }

  // 用一组「现存会话 id」对账隐藏集：剔除已不存在（被物理删 / relay 已不再上报）的隐藏 id，
  // 防隐藏集随会话流转无限增长。无现存项命中也不会误删（只交集保留）。
  function reconcile(liveIds: Iterable<string>) {
    const live = liveIds instanceof Set ? liveIds : new Set(liveIds)
    let changed = false
    const next = new Set<string>()
    for (const id of hidden.value) {
      if (live.has(id)) next.add(id)
      else changed = true
    }
    if (changed) {
      hidden.value = next
      persist(next)
    }
  }

  return { hidden, isHidden, hide, unhide, reconcile }
})
