<script setup lang="ts">
// 设计过的二次确认弹窗（P12 WS-12 收尾）：替换原生 window.confirm()。
// 为什么不用原生 confirm：① 样式脱节、不符云鸢设计语言；② 危险动作两按钮等权、无法强调；
// ③ 文案无法分层讲清后果；④ 原生 dialog 冻结页面、阻塞 Playwright / vitest 自动化。
//
// 复用 OnboardModal / 会话舞台确认框的视觉 token（遮罩、白卡、圆角、--vermilion 等），不引第三方库。
// 交互对齐 ContextMenu：Esc 关、点遮罩关。可被 vitest mount 测试（不冻结页面）。
import { nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { t } from '../i18n'

// 根节点是 Teleport，attrs（data-testid 等）手动落到遮罩上，保持原来「落在遮罩根」的行为。
defineOptions({ inheritAttrs: false })

const props = withDefaults(
  defineProps<{
    open: boolean
    title: string
    // message：单段说明。lines：分层 / 多行后果（逐条列出），二者可并存（message 在上、lines 列在下）。
    message?: string
    lines?: string[]
    confirmLabel?: string
    cancelLabel?: string
    // danger：破坏性动作样式（朱红主按钮），把「确认」权重拉高于「取消」。
    danger?: boolean
    busy?: boolean
    // confirmDisabled：确认前还差一步（要勾选、要输入）时让确认键不可点；取消照常。
    confirmDisabled?: boolean
    // acknowledge：只是告知、没有可确认的动作（如「还在用，暂时删不了」）——只留一个按钮，回车 / Esc 都是关。
    acknowledge?: boolean
    // inDialog：放在 showModal 打开的原生 <dialog> 里时就地渲染——模态 dialog 在浏览器顶层，挂到 body 的遮罩再高的 z-index 也会被它盖住、点不到。
    inDialog?: boolean
  }>(),
  {
    message: '',
    lines: () => [],
    confirmLabel: '',
    cancelLabel: '',
    danger: false,
    busy: false,
    confirmDisabled: false,
    acknowledge: false,
    inDialog: false,
  },
)

const emit = defineEmits<{ (e: 'confirm'): void; (e: 'cancel'): void }>()

// 焦点管理：打开时聚焦「取消」按钮——危险动作默认落在安全选项上，避免误触确认。
const cancelBtn = ref<HTMLButtonElement | null>(null)
const confirmBtn = ref<HTMLButtonElement | null>(null)

function onConfirm() {
  if (props.busy || props.confirmDisabled) return
  emit('confirm')
}
function onCancel() {
  if (props.busy) return
  emit('cancel')
}
// 点遮罩（仅自身、非卡片内）即取消。
function onBackdrop(e: MouseEvent) {
  if (e.target === e.currentTarget) onCancel()
}
// Esc 关 = 取消（与 ContextMenu 一致）。
function onKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape') onCancel()
}

watch(
  [() => props.open, () => props.acknowledge],
  ([open], prev) => {
    if (open && prev?.[0]) {
      // 同一个弹窗从「确认」切到「告知」：焦点挪到唯一的按钮上。
      nextTick(() => (props.acknowledge ? confirmBtn.value : cancelBtn.value)?.focus())
      return
    }
    if (open) {
      window.addEventListener('keydown', onKeydown)
      // 渲染后聚焦取消按钮（更安全的默认焦点）。
      nextTick(() => (props.acknowledge ? confirmBtn.value : cancelBtn.value)?.focus())
    } else {
      window.removeEventListener('keydown', onKeydown)
    }
  },
)

onBeforeUnmount(() => window.removeEventListener('keydown', onKeydown))
</script>

<template>
  <Teleport to="body" :disabled="inDialog">
    <!-- 挂到 body（inDialog 时就地，随外层模态 dialog 一起在顶层）：遮罩 fixed 的参照是视口，不被设备页右栏等祖先的 transform / filter / contain 困住。 -->
  <div v-if="open" class="cd-mask" v-bind="$attrs" @click="onBackdrop">
    <div
      class="cd-box"
      role="alertdialog"
      aria-modal="true"
      :aria-label="title"
    >
      <div class="cd-title">{{ title }}</div>
      <div v-if="message" class="cd-message">{{ message }}</div>
      <!-- 分层后果：逐条列出（如永久移除：吊销凭证 / 删记录 / daemon 停服 / 需本机卸载）。 -->
      <ul v-if="lines.length" class="cd-lines">
        <li v-for="(line, i) in lines" :key="i">{{ line }}</li>
      </ul>
      <!-- 额外内容槽（如删机器的「同时清除归档」勾选）：在后果列表与操作按钮之间。 -->
      <slot />
      <div class="cd-acts">
        <button
          v-if="!acknowledge"
          ref="cancelBtn"
          type="button"
          class="cd-btn cd-cancel"
          :disabled="busy"
          @click="onCancel"
        >
          {{ cancelLabel || t('common.cancel') }}
        </button>
        <button
          ref="confirmBtn"
          type="button"
          class="cd-btn cd-confirm"
          :class="{ danger: danger && !acknowledge }"
          :disabled="busy || confirmDisabled"
          @click="onConfirm"
        >
          {{ confirmLabel || t('common.confirm') }}
        </button>
      </div>
    </div>
  </div>
  </Teleport>
</template>

<style scoped>
.cd-mask {
  position: fixed;
  inset: 0;
  background: rgba(var(--mask-rgb), 0.4);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: var(--z-confirm);
  padding: 20px;
}
.cd-box {
  width: min(440px, 92vw);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 22px 24px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
  max-height: calc(100vh - 40px);
  overflow-y: auto;
}
.cd-title {
  font-size: 16px;
  font-weight: 600;
  color: var(--ink);
  margin-bottom: 10px;
}
.cd-message {
  font-size: 13px;
  color: var(--ink-2);
  line-height: 1.65;
  margin-bottom: 12px;
}
/* 分层后果列表：朱红小项符号，逐条把「永久移除会发生什么」讲清。 */
.cd-lines {
  list-style: none;
  margin: 0 0 14px;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 7px;
}
.cd-lines li {
  position: relative;
  padding-left: 16px;
  font-size: 13px;
  color: var(--ink-2);
  line-height: 1.6;
}
.cd-lines li::before {
  content: '';
  position: absolute;
  left: 2px;
  top: 8px;
  width: 5px;
  height: 5px;
  border-radius: 50%;
  background: var(--ink-faint);
}
.cd-acts {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
  margin-top: 4px;
}
.cd-btn {
  font-size: 13px;
  padding: 8px 16px;
  border-radius: 8px;
  cursor: pointer;
  font-family: inherit;
  border: 1px solid var(--line);
}
.cd-btn:disabled { opacity: .58; cursor: default; }
.cd-cancel {
  background: var(--paper-2);
  color: var(--ink-2);
}
.cd-cancel:hover {
  background: var(--paper-3);
}
/* 中性确认（如轮换 token）：靛蓝实心。 */
.cd-confirm {
  background: var(--azure);
  border-color: var(--azure);
  color: var(--on-accent);
}
/* 危险确认（永久移除）：朱红实心，权重压过取消。 */
.cd-confirm.danger {
  background: var(--vermilion);
  border-color: var(--vermilion);
  color: var(--on-accent);
}
.cd-confirm:hover {
  opacity: 0.92;
}
</style>
