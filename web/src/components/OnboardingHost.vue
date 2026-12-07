<script setup lang="ts">
import { onMounted, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { useOnboardingStore } from '../stores/onboarding'
import { useAuthStore } from '../stores/auth'
import { useUiModeStore } from '../stores/uiMode'
import { useFocusStore } from '../stores/focus'
import OnboardingTutorial from './OnboardingTutorial.vue'

// OnboardingHost 在 App 根协调首登引导，跨路由保持挂载。
//   · 鉴权态变化 → hydrate（first-paint 缓存）+ load（服务端权威）/ 登出重置
//   · 首登（已 loaded、从未看过引导 tourSeen=false、桌面）→ **自动播放一次全屏交互教程**（OnboardingTutorial），并标记已看
//   · 顶栏「?」(OnboardingHelp) 随时重看（ob.openTutorial）
// 旧的 driver.js 微 tour + checklist 浮层 + 48h 多机干预卡已移除（用户反馈：传统引导没啥用，首登直接放交互教程）。
const props = defineProps<{ narrow?: boolean }>()

const ob = useOnboardingStore()
const auth = useAuthStore()
const uiMode = useUiModeStore()
const focus = useFocusStore()
const { user, isAuthed } = storeToRefs(auth)

// ── 鉴权态：登录拉状态、登出重置 ──
function syncAuth(authed: boolean) {
  const id = user.value?.id || ''
  if (authed && id) {
    ob.hydrate(id) // first-paint：本地缓存先上（不闪空）
    void ob.load(id) // 服务端权威（best-effort）
  } else if (!authed) {
    ob.resetAll() // 登出：清本地镜像
    ob.loaded = false
  }
}
onMounted(() => syncAuth(isAuthed.value))
watch(isAuthed, (a) => syncAuth(a))

// ── 首登自动播一次交互教程 ──
// 条件：服务端态已拉到（loaded）、从未看过引导（tourSeen=false，跨设备持久）、桌面（narrow 移动端不自动弹，留「?」手动看）。
// 复用持久化的 tourSeen 作「首登引导已展示过」标记 → 只自动播一次；之后点顶栏「?」可随时重看。
// 次序：同意协议 → 选使用方式 → 新手引导。使用方式的第一次读取还没落定、或账号还没选过（选择框在屏上）时先等着；
// 读不到使用方式（settled 但没 loaded）不拦引导，needsChoice 只在读到且确实没选过时为真。
watch(
  () => ob.loaded && uiMode.settled && !uiMode.needsChoice && !focus.needsChoice,
  (ready) => {
    // 创作者不自动播放开发者的交互教程（CZ0 原型：创作页自带一行起步提示）。
    if (ready && !ob.state.tourSeen && !props.narrow && focus.effective === 'developer') {
      ob.openTutorial()
      ob.setTourSeen()
    }
  },
  { immediate: true },
)
</script>

<template>
  <template v-if="isAuthed">
    <!-- 交互教程（全屏分步动画）：首登自动播一次 + 顶栏「?」主动唤起，挂根层跨路由存活 -->
    <OnboardingTutorial :open="ob.tutorialOpen" @close="ob.closeTutorial()" />
  </template>
</template>
