// 派生结果的身份复用：每次重算后，内容没变的对象 / 数组换回上一次的同一个，
// 这样 Vue 比较 props 时按引用相等跳过重渲染，只有真正变化的那一项会重画。

const isObj = (v: unknown): v is Record<string, unknown> => typeof v === 'object' && v !== null

function sameFields(a: Record<string, unknown>, b: Record<string, unknown>): boolean {
  const ka = Object.keys(a)
  if (ka.length !== Object.keys(b).length) return false
  for (const k of ka) if (!(k in b) || a[k] !== b[k]) return false
  return true
}

/** 深度 2 相等：顶层字段逐个 `===`；字段值是对象 / 数组时再比一层（数组逐元素、对象逐字段 `===`）。 */
export function sameShallow2(a: unknown, b: unknown): boolean {
  if (a === b) return true
  if (!isObj(a) || !isObj(b) || Array.isArray(a) !== Array.isArray(b)) return false
  const ka = Object.keys(a)
  if (ka.length !== Object.keys(b).length) return false
  for (const k of ka) {
    if (!(k in b)) return false
    const x = a[k]
    const y = b[k]
    if (x === y) continue
    if (!isObj(x) || !isObj(y) || Array.isArray(x) !== Array.isArray(y) || !sameFields(x, y)) return false
  }
  return true
}

// 每个返回的 byKey 对应它那一次的 list：下一次全部复用时据此把上一次的数组本身还回去。
const listOf = new WeakMap<object, readonly unknown[]>()

/**
 * 按键与上一次对齐：同键且内容相同（same）的换成上一次的对象。
 * 逐项都换成了旧对象、且长度与顺序和上一次相同时，list 就是上一次的数组本身。
 */
export function reuseBy<T extends object>(prev: ReadonlyMap<string, T>, next: readonly T[], keyOf: (x: T) => string, same: (a: T, b: T) => boolean): { list: T[]; byKey: Map<string, T> } {
  const byKey = new Map<string, T>()
  const list: T[] = new Array<T>(next.length)
  let allOld = true
  for (let i = 0; i < next.length; i++) {
    const n = next[i]!
    const key = keyOf(n)
    const old = prev.get(key)
    const v = old !== undefined && same(old, n) ? old : n
    if (v !== old) allOld = false
    list[i] = v
    byKey.set(key, v)
  }
  const before = listOf.get(prev) as T[] | undefined
  if (allOld && before && before.length === list.length && before.every((x, i) => x === list[i])) {
    listOf.set(byKey, before)
    return { list: before, byKey }
  }
  listOf.set(byKey, list)
  return { list, byKey }
}

/** 条目 / 对象按 id 复用：相等判定是深度 2（sameShallow2）。 */
export function reuseById<T extends object>(prev: ReadonlyMap<string, T>, next: readonly T[], keyOf: (x: T) => string): { list: T[]; byKey: Map<string, T> } {
  return reuseBy(prev, next, keyOf, sameShallow2)
}
