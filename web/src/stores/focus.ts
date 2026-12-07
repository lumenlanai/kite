import { defineStore } from 'pinia'
import { computed } from 'vue'
import type { Focus } from '../api/uiPrefs'
import { useUiModeStore } from './uiMode'

// 账号的默认模式：打开云鸢进入创作台（creator）还是控制台（developer）。两种模式都能用全部功能。
// 数据只有一份——账号偏好里的 focus（与「使用方式」、界面语言同一份、同一个版本号），本 store 只是它的读写门面：
//   · null       = 新账号还没选过（只有 focus 与使用方式都没选过才弹首登选择，I8）；
//   · developer  = 控制台（「先跳过」也写这个值）；老账号没有这一项，读作 developer、不写库；
//   · creator    = 创作台（首登选「创作」时同时把使用方式定为对话模式，一次写完，不再追问第二个问题）。
export type { Focus }

export const useFocusStore = defineStore('focus', () => {
  const prefs = useUiModeStore()

  const focus = computed<Focus | null>(() => prefs.focus)
  const saving = computed(() => prefs.focusSaving)
  // 首登选择只给新账号：默认模式与使用方式都没选过。老账号（有使用方式、没有默认模式）按开发者处理，不弹、不写库。
  const needsChoice = computed(() => prefs.loaded && prefs.focus === null && prefs.mode === null)
  // 没读到、没选过都按开发者现状展示。
  const effective = computed<Focus>(() => prefs.focus ?? 'developer')

  /** 改默认模式。成功返回 true；失败时保持原值。创作者首登时同一次写入里带上对话模式。 */
  function choose(next: Focus): Promise<boolean> {
    return prefs.chooseFocus(next, { withEasy: next === 'creator' })
  }

  /** 先跳过：按开发者现状展示，接着照旧问「使用方式」。 */
  function skip(): Promise<boolean> {
    return choose('developer')
  }

  /**
   * 新账号直接从创作页进来（分享页「我也来做一个」、营销站按钮）：就当选了创作，不再弹身份选择（I8、U7）。
   * 只对新账号（默认模式与使用方式都没选过）生效；已经选过的人进创作台不改任何偏好。
   */
  async function enterFromCreate(): Promise<void> {
    if (!needsChoice.value) return
    await choose('creator')
  }

  return { focus, effective, saving, needsChoice, choose, skip, enterFromCreate }
})
