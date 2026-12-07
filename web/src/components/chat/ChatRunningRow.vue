<script setup lang="ts">
// 在跑的动作：对话流里单独一行「执行命令中」/「使用工具中」，整行文字上有一道微光缓缓扫过；做完那一刻这一行消失，
// 动作并入紧挨着的同类已完成行（chatRows）。图标与已完成行用同一枚，并入时只有文字变化。
import { computed } from 'vue'
import { locale } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import { ACTION_ICON } from './chatActionIcons'
import type { ActionKind } from './chatTypes'

// leaving：这个动作刚做完、已并进上一组，这一行正在收起（高度从满到 0），读屏不再念它。
const props = defineProps<{ kind: ActionKind; command: boolean; leaving?: boolean }>()
const emit = defineEmits<{ gone: [] }>()
// 收起的过渡走完（高度到 0）就通知上层把这一行拿掉；过渡被停住（比如视觉门取帧）时这一行就一直留着。
function onTransitionEnd(e: TransitionEvent) {
  if (props.leaving && e.target === e.currentTarget && e.propertyName === 'grid-template-rows') emit('gone')
}
const words = computed(() => chatMessages[locale.value])
const text = computed(() => (props.command ? words.value.actRunningCommand : words.value.actRunningTool))
</script>

<template>
  <div class="crr-wrap" :class="{ leaving }" data-testid="chat-running-row" :data-kind="command ? 'command' : 'tool'" :data-leaving="leaving ? 'true' : undefined" :aria-hidden="leaving ? 'true' : undefined" @transitionend="onTransitionEnd">
    <div class="crr">
      <i class="wb-ico crr-ic" :style="{ '--src': `url(${ACTION_ICON[kind]})` }" aria-hidden="true"></i>
      <span class="crr-text" data-testid="chat-running-text">{{ text }}</span>
    </div>
  </div>
</template>

<style scoped>
/* 出现 / 消失时这一行的高度从 0 到满（或反过来）平滑过渡：做完并入上一组那一刻，下面的内容不是猛地上提一行。 */
.crr-wrap { display: grid; grid-template-rows: 1fr; transition: grid-template-rows .18s ease, opacity .18s ease; animation: crr-in .18s ease; }
.crr-wrap > .crr { min-height: 0; overflow: hidden; }
.crr-wrap.leaving { grid-template-rows: 0fr; opacity: 0; }
@keyframes crr-in { from { grid-template-rows: 0fr; opacity: 0; } }
/* 行高与字号同已完成的动作行（.car-head）：并入时这一行换成那一行，行高一致。 */
.crr { display: flex; align-items: center; gap: 8px; min-width: 0; padding: 3px 0; font-size: 13.5px; }
.crr-ic { width: 15px; height: 15px; color: var(--ink-faint); }
.crr-text {
  /* 光要看得出来而不是「克制到看不见」：基色与光色在 CIEDE2000 上拉开，靠亮度差 + 色相（品牌蓝）+ 宽度 + 时长显出来。
     浅色：基色向 --ink 偏一点（比已完成行的 --ink-2 略深），光是饱和的 --azure-strong 原色；
     深色：基色向底色偏一点（比 --ink-2 略暗），光向白偏、带一点 --azure-ink 的蓝，像一道亮光扫过。
     两套主题分开定、都在现有色板里；基色与光色对 paper / paper-2 / paper-3 都 ≥ 4.5:1，两色的 CIEDE2000 色差有下限
     （ChatRunningRow.test.ts 按 kite.css 的色值算）。 */
  --crr-base: color-mix(in srgb, var(--ink-2) 60%, var(--ink));
  --crr-glint: var(--azure-strong);
  min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--crr-base);
}
:root[data-theme='dark'] .crr-text {
  --crr-base: color-mix(in srgb, var(--ink-2) 85%, var(--paper-3));
  --crr-glint: color-mix(in srgb, var(--on-accent) 90%, var(--azure-ink));
}
@supports ((-webkit-background-clip: text) or (background-clip: text)) {
  .crr-text {
    /* 渐变图是文字盒的 3 倍宽：正中一道光（中间 8% 是满色、两侧各 6% 柔和过渡到基色，落在字上约占字宽的 35%），其余全是基色。
       背景位置只在 100% → 0% 之间走，图的覆盖区间 [−2p, 3−2p]（盒宽为 1）恒包含 [0, 1]，任意一帧每个字下面都有背景；
       光心从字左侧 0.5 个字宽外走到右侧 0.5 个字宽外，每一轮约 2/3 的时间光在字上。匀速、周期 2 秒。 */
    background: linear-gradient(100deg, var(--crr-base) 0 40%, var(--crr-glint) 46% 54%, var(--crr-base) 60% 100%) 100% 0 / 300% 100% no-repeat;
    -webkit-background-clip: text; background-clip: text; color: transparent;
    animation: crr-shim 2s linear infinite;
  }
}
@keyframes crr-shim { from { background-position: 100% 0; } to { background-position: 0% 0; } }
@media (prefers-reduced-motion: reduce) {
  .crr-wrap { transition: none; animation: none; }
  .crr-text { animation: none; background: none; -webkit-background-clip: border-box; background-clip: border-box; color: var(--crr-base); }
}
</style>
