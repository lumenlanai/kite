import { ref, type InjectionKey, type Ref } from 'vue'

/** 左栏与条目之间的选中状态：KRail 提供，KRailItem 取用；不在 KRail 里使用时退化为「谁也没选中」。 */
export interface RailContext {
  active: Ref<string | undefined>
  select: (key: string) => void
}

export const RAIL_KEY: InjectionKey<RailContext> = Symbol('kite-rail')
export const NO_RAIL: RailContext = { active: ref<string | undefined>(undefined), select: () => {} }
