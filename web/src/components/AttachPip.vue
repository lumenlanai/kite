<script setup lang="ts">
import { onBeforeUnmount, onMounted, reactive, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { useAttachStore } from '../stores/attach'
import { useFleetStore } from '../stores/fleet'
import TerminalView from './TerminalView.vue'
import { t } from '../i18n'

// AttachPip —— 「接管观察」画中画。
// E 批定位收敛（[E1 真机验反馈]）：小屏是**缩略直播 + 切换器**，不是阅读/操作面——
//   - 终端走 TerminalView passive 模式：按镜像会话 PTY 出生尺寸固定行列渲染（不 fit 小盒子、不上报 resize，
//     杜绝把远端 TUI 挤成窄列 + 与主视图争抢），整体按量得的实际像素 CSS scale 进小盒、底部对齐（live 输入行优先可见）；
//   - 点击小屏 = 与主视图互换（镜像会话进大屏看/接手打字，PiP 转显换出去的会话）；
//   - follow 恒开（[E2]）：输出恒贴底，交还/退出控制后不会停在半截。
// 「接手 ↔ 交还」按钮保留（切 relay input 门控），实际打字在互换后的主视图进行。断开即收回授权。
const attach = useAttachStore()
const fleet = useFleetStore()
const { active, swap } = storeToRefs(attach)

// 主视图被用户从别处切走 → 互换态失效（PiP 回显镜像会话）。
watch(
  () => fleet.currentSession?.id,
  (id) => attach.syncSwap(id ?? undefined),
)

function isUser(inputOwner?: string): boolean {
  return inputOwner === 'user'
}
async function toggle(id: string, inputOwner?: string) {
  if (isUser(inputOwner)) await attach.handback(id)
  else await attach.takeover(id)
}

// ── 缩略缩放（[E1]）：量取 xterm 实际渲染网格（.xterm-screen）像素尺寸 → scale 适配小盒 ──
// passive 终端行列固定、字号同主题（可读性不重要，缩略即可），渲染像素宽高恒定；量到后按
// min(盒宽/网格宽, 盒高/网格高, 1) 双向适配。xterm 渲染是异步落 DOM 的 → rAF 重试量取（上限 ~2s），
// 量不到（极端环境）回落 scale=1 + overflow:hidden（诚实降级，不空白）。
const bodyEls = new Map<string, HTMLElement>()
const grids = reactive<Record<string, { w: number; h: number; scale: number }>>({})
let rafId: number | null = null
let tries = 0

function setBodyEl(id: string, el: unknown) {
  if (el instanceof HTMLElement) bodyEls.set(id, el)
  else bodyEls.delete(id)
}

function measureAll(): boolean {
  let allDone = true
  for (const [id, el] of bodyEls) {
    const screen = el.querySelector<HTMLElement>('.xterm-screen')
    const w = screen?.offsetWidth ?? 0
    const h = screen?.offsetHeight ?? 0
    if (!w || !h) {
      allDone = false
      continue
    }
    const scale = Math.min(el.clientWidth / w, el.clientHeight / h, 1)
    const prev = grids[id]
    if (!prev || prev.w !== w || prev.h !== h || Math.abs(prev.scale - scale) > 0.001) grids[id] = { w, h, scale }
  }
  return allDone
}

// rAF 重试量取：挂载 / PiP 集变化 / 窗口变化后网格像素可能尚未落定或已改变。
function scheduleMeasure() {
  tries = 0
  if (rafId != null) return
  const tick = () => {
    rafId = null
    const done = measureAll()
    tries += 1
    if (!done && tries < 120 && typeof requestAnimationFrame === 'function') rafId = requestAnimationFrame(tick)
  }
  if (typeof requestAnimationFrame === 'function') rafId = requestAnimationFrame(tick)
  else measureAll()
}

watch(
  () => active.value.map((a) => a.id + ':' + (attach.pipSessionId(a) ?? '')).join(','),
  () => scheduleMeasure(),
)
onMounted(() => {
  scheduleMeasure()
  window.addEventListener('resize', scheduleMeasure)
})
onBeforeUnmount(() => {
  window.removeEventListener('resize', scheduleMeasure)
  if (rafId != null && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(rafId)
  rafId = null
})

function gridStyle(id: string): Record<string, string> {
  const g = grids[id]
  if (!g) return {}
  return { width: `${g.w}px`, height: `${g.h}px`, transform: `scale(${g.scale})` }
}
</script>

<template>
  <div class="pip-layer">
    <div v-for="att in active" :key="att.id" class="pip" data-testid="attach-pip">
      <div class="pip-head">
        <span class="pd"></span>
        <span class="pt">{{ att.targetMachine }} · {{ att.kind }}</span>
        <span class="ro" :class="{ act: isUser(att.inputOwner) }" data-testid="pip-mode">
          {{ isUser(att.inputOwner) ? t('attach.pip.youOperate') : t('attach.pip.readonly') }}
        </span>
        <!-- 接入附带的临时整机放行如实可见：存续期标注，断开/到期随接入一起消失。 -->
        <span v-if="att.grant" class="gr" data-testid="pip-grant" :title="t('attach.grantBadgeTip')">
          {{ t('attach.grantBadge') }}
        </span>
        <span class="sp"></span>
        <button
          type="button"
          class="pbtn"
          :class="{ act: isUser(att.inputOwner) }"
          :title="isUser(att.inputOwner) ? t('attach.pip.handback') : t('attach.pip.takeover')"
          :aria-label="isUser(att.inputOwner) ? t('attach.pip.handback') : t('attach.pip.takeover')"
          data-testid="pip-toggle"
          @click="toggle(att.id, att.inputOwner)"
        >
          <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <path d="M4 9h13l-3-3" />
            <path d="M20 15H7l3 3" />
          </svg>
        </button>
        <button
          type="button"
          class="pbtn"
          :title="t('attach.pip.detach')"
          :aria-label="t('attach.pip.detach')"
          data-testid="pip-detach"
          @click="attach.detach(att.id)"
        >
          <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <path d="M9 21H6a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h3" />
            <path d="M16 16l4-4-4-4" />
            <path d="M20 12H10" />
          </svg>
        </button>
      </div>
      <div :ref="(el) => setBodyEl(att.id, el)" class="pip-body">
        <!-- 被动缩略（[E1]）：固定行列 + CSS scale 底部对齐；:key 让互换切换会话时干净重建订阅。 -->
        <div class="pip-grid" :style="gridStyle(att.id)">
          <TerminalView :key="attach.pipSessionId(att) ?? 'none'" :session-id="attach.pipSessionId(att) ?? null" :active="false" :passive="true" :follow="true" />
        </div>
        <!-- 点击互换层（[E1]）：小屏不承载交互（防插手/误触），整面即「与主屏互换」按钮。 -->
        <button
          type="button"
          class="pip-swap"
          :title="swap?.attachId === att.id ? t('attach.pip.swapBack') : t('attach.pip.swapTip')"
          :aria-label="swap?.attachId === att.id ? t('attach.pip.swapBack') : t('attach.pip.swapTip')"
          data-testid="pip-swap"
          @click="attach.toggleSwap(att.id)"
        >
          <span class="swap-hint">
            <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <path d="M4 9h13l-3-3" />
              <path d="M20 15H7l3 3" />
            </svg>
            {{ swap?.attachId === att.id ? t('attach.pip.swapBack') : t('attach.pip.swapTip') }}
          </span>
        </button>
      </div>
      <!-- 底部状态行：接手中 / 远端跑初始任务中 / 空闲（引导接手或吩咐 agent）三态。 -->
      <div class="pip-foot" data-testid="pip-foot">
        <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7S2 12 2 12Z" />
          <circle cx="12" cy="12" r="2.5" />
        </svg>
        {{ isUser(att.inputOwner) ? t('attach.pip.footUser') : att.initialTask ? t('attach.pip.footAgent') : t('attach.pip.footIdle') }}
      </div>
    </div>
  </div>
</template>

<style scoped>
.pip-layer {
  position: absolute;
  /* 挂会话页 .main（E 批提层后）：避开顶部会话 tab 栏（sess-bar）。 */
  top: 56px;
  right: 12px;
  z-index: 40;
  display: flex;
  flex-direction: column;
  gap: 10px;
  pointer-events: none;
}
.pip {
  pointer-events: auto;
  width: min(340px, 46vw);
  background: #141d26;
  border: 1px solid #33475a;
  border-radius: 11px;
  overflow: hidden;
  box-shadow: 0 16px 40px rgba(0, 0, 0, 0.42);
}
@media (prefers-reduced-motion: no-preference) {
  .pip {
    animation: pip-in 0.22s cubic-bezier(0.22, 0.8, 0.2, 1);
  }
  @keyframes pip-in {
    from {
      opacity: 0;
      transform: translateY(-6px) scale(0.96);
    }
  }
}
.pip-head {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 7px 9px;
  background: #1a2530;
  border-bottom: 1px solid #2b3a48;
}
.pip-head .pd {
  width: 7px;
  height: 7px;
  border-radius: 999px;
  background: #57bfa0;
  flex: none;
}
.pip-head .pt {
  font-family: var(--mono);
  font-size: 11.5px;
  color: #c6d0da;
  font-weight: 600;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  min-width: 0;
}
.pip-head .ro {
  font-family: var(--sans);
  font-size: 10px;
  color: #0f151c;
  background: #7a8b9a;
  border-radius: 4px;
  padding: 1px 6px;
  white-space: nowrap;
  flex: none;
}
.pip-head .ro.act {
  background: #d9a441;
}
/* 临时整机放行标注：描边中性徽标，随暗色头部配色（同 .ro 邻里），不喧。 */
.pip-head .gr {
  font-family: var(--sans);
  font-size: 10px;
  color: #c6d0da;
  border: 1px solid #33475a;
  border-radius: 4px;
  padding: 0 5px;
  white-space: nowrap;
  flex: none;
}
.pip-head .sp {
  flex: 1;
  min-width: 4px;
}
.pip-head .pbtn {
  border: 1px solid #2b3a48;
  background: none;
  color: #7a8b9a;
  border-radius: 6px;
  padding: 3px;
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
}
.pip-head .pbtn:hover {
  color: #c6d0da;
  border-color: #4a5f74;
}
.pip-head .pbtn.act {
  color: #d9a441;
  border-color: #d9a441;
}
.pip-body {
  position: relative;
  height: 172px;
  overflow: hidden;
  background: #1b2631;
}
/* 缩略网格（[E1]）：像素尺寸=量得的 xterm 网格，scale 适配小盒；底部对齐让 live 输入行/最新输出优先可见。 */
.pip-grid {
  position: absolute;
  left: 0;
  bottom: 0;
  transform-origin: bottom left;
}
/* 点击互换层（[E1]）：整面按钮，替代旧只读遮罩（缩略恒不可直接交互）；悬浮浮现提示。 */
.pip-swap {
  position: absolute;
  inset: 0;
  border: 0;
  padding: 0;
  background: transparent;
  cursor: pointer;
  display: flex;
  align-items: flex-end;
  justify-content: center;
}
.pip-swap .swap-hint {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  margin-bottom: 8px;
  padding: 3px 9px;
  border-radius: 999px;
  font-size: 10.5px;
  font-family: var(--sans);
  color: #dbe4ec;
  background: rgba(15, 21, 28, 0.82);
  border: 1px solid #33475a;
  opacity: 0;
  transition: opacity 0.15s ease;
  pointer-events: none;
}
@media (prefers-reduced-motion: reduce) {
  .pip-swap .swap-hint {
    transition: none;
  }
}
.pip-swap:hover .swap-hint,
.pip-swap:focus-visible .swap-hint {
  opacity: 1;
}
.pip-foot {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 5px 11px 8px;
  font-size: 10px;
  color: #7a8b9a;
  font-family: var(--sans);
}
</style>
