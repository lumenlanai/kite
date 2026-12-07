<script setup lang="ts">
// 点对点委派对话框（design）：把 target 整台只开放给某一台控制机 + 期限。
// **无命令**——预授权授的是通道，不是命令（design 核心原则）。提交经 authz.delegate → guardedFetch 触发操作密码门
//（全局 OpPasswordDialog），通过后设 ③点对点委派。设立即高权（常设跨机 RCE 通道），故过操作密码；越权（跨 owner）relay 拒。
import { computed, ref, watch } from 'vue'
import { t, type MessageKey } from '../../i18n'
import { useAuthzStore } from '../../stores/authz'
import type { Machine } from '../../wire/view'

// target 固定（机群树「委派此机器」入口）时只挑控制方；target 为空且传 targets（授权中心「设立」入口，
// 选择授权方前先选被委派机。两步使用同一对话框和操作密码 gate。
const props = defineProps<{ open: boolean; target: Machine | null; controllers: Machine[]; targets?: Machine[] }>()
const emit = defineEmits<{ (e: 'close'): void }>()

const authz = useAuthzStore()

// 期限选项（秒）：8 小时 / 30 天 / 长期（0 = 无 expiry）。用户自选、不封顶（design）。
const TERMS: { key: MessageKey; seconds: number }[] = [
  { key: 'authz.dur.8h', seconds: 28800 },
  { key: 'authz.dur.30d', seconds: 2592000 },
  { key: 'authz.dur.longterm', seconds: 0 },
]
const term = ref(TERMS[0].seconds)
const controllerId = ref('')
const targetId = ref('')
const busy = ref(false)
const errorMsg = ref('')

// 目标选择模式：无固定 target 且传了 targets（授权中心「设立」入口）。
const pickTarget = computed(() => !props.target && props.targets != null)
// 生效目标：固定 target 优先，否则取用户所选。
const effectiveTarget = computed<Machine | null>(() => props.target ?? props.targets?.find((m) => m.id === targetId.value) ?? null)
// 控制方候选：排除当前所选被委派机（不能委派给自身）。固定 target 时 controllers 已由上游剔除。
const availableControllers = computed<Machine[]>(() => props.controllers.filter((m) => m.id !== effectiveTarget.value?.id))

// 打开时默认选第一台候选（immediate：mount 即 open=true 也初始化，不然默认无选中致提交禁用）。
watch(
  () => props.open,
  (open) => {
    if (open) {
      targetId.value = props.target ? '' : (props.targets?.[0]?.id ?? '')
      controllerId.value = availableControllers.value[0]?.id ?? ''
      term.value = TERMS[0].seconds
      errorMsg.value = ''
      busy.value = false
    }
  },
  { immediate: true },
)
// 换被委派机后控制方若与其撞车 / 不在候选内，回落第一台可用控制方。
watch(targetId, () => {
  if (controllerId.value === targetId.value || !availableControllers.value.some((m) => m.id === controllerId.value)) {
    controllerId.value = availableControllers.value[0]?.id ?? ''
  }
})

function machineLabel(m: Machine): string {
  return m.displayName?.trim() || m.hostname || m.id
}
const targetLabel = computed(() => (effectiveTarget.value ? machineLabel(effectiveTarget.value) : ''))
const hasController = computed(() => availableControllers.value.length > 0)

async function submit() {
  const tgt = effectiveTarget.value
  if (busy.value || !tgt || !controllerId.value) return
  busy.value = true
  errorMsg.value = ''
  try {
    await authz.delegate(controllerId.value, tgt.id, term.value)
    emit('close')
  } catch (e) {
    errorMsg.value = (e as Error).message || t('authz.actionFailed')
  } finally {
    busy.value = false
  }
}
function close() {
  if (busy.value) return
  emit('close')
}
</script>

<template>
  <div v-if="props.open && (props.target || pickTarget)" class="dlg-scrim" @click.self="close">
    <div class="dlg-box" role="dialog" aria-modal="true" data-testid="delegate-dialog">
      <div class="dlg-head">
        <span class="dlg-title">{{ pickTarget ? t('authz.delegate.titleNew') : t('authz.delegate.title', { name: targetLabel }) }}</span>
        <button type="button" class="dlg-x" :aria-label="t('common.close')" @click="close">×</button>
      </div>
      <p class="dlg-sub">{{ pickTarget ? t('authz.delegate.subNew') : t('authz.delegate.sub') }}</p>

      <!-- 被委派机 picker（仅「设立」入口）：先挑要开放哪台机器。 -->
      <div v-if="pickTarget" class="field">
        <div class="label">{{ t('authz.delegate.targetLabel') }}</div>
        <div v-if="(props.targets?.length ?? 0) > 0" class="picker-list" role="radiogroup">
          <button
            v-for="m in props.targets"
            :key="m.id"
            type="button"
            class="picker-row"
            :class="{ on: targetId === m.id }"
            role="radio"
            :aria-checked="targetId === m.id"
            data-testid="delegate-target-opt"
            @click="targetId = m.id"
          >
            <span class="dot" :class="{ off: !m.online }"></span>
            <span class="mono">{{ machineLabel(m) }}</span>
          </button>
        </div>
        <div v-else class="empty">{{ t('authz.delegate.noTarget') }}</div>
      </div>

      <!-- 控制方 picker（无命令）。 -->
      <div class="field">
        <div class="label">{{ t('authz.delegate.controller') }}</div>
        <div v-if="hasController" class="picker-list" role="radiogroup">
          <button
            v-for="m in availableControllers"
            :key="m.id"
            type="button"
            class="picker-row"
            :class="{ on: controllerId === m.id }"
            role="radio"
            :aria-checked="controllerId === m.id"
            @click="controllerId = m.id"
          >
            <span class="dot" :class="{ off: !m.online }"></span>
            <span class="mono">{{ machineLabel(m) }}</span>
          </button>
        </div>
        <div v-else class="empty">{{ t('authz.delegate.noController') }}</div>
      </div>

      <!-- 期限 seg（无命令）。 -->
      <div class="field">
        <div class="label">{{ t('authz.delegate.term') }}</div>
        <span class="seg" role="radiogroup">
          <button
            v-for="tm in TERMS"
            :key="tm.key"
            type="button"
            class="seg-opt"
            :class="{ on: term === tm.seconds }"
            role="radio"
            :aria-checked="term === tm.seconds"
            @click="term = tm.seconds"
          >
            {{ t(tm.key) }}
          </button>
        </span>
      </div>

      <!-- 范围（整台开放，无命令）。 -->
      <div class="field">
        <div class="label">{{ t('authz.delegate.scope') }}</div>
        <div class="scope-row">
          {{ t('authz.delegate.scopeVal') }}
          <span class="scope-k">{{ t('authz.delegate.scopeHint') }}</span>
        </div>
      </div>

      <p class="note">{{ t('authz.delegate.note') }}</p>
      <p v-if="errorMsg" class="dlg-err" role="alert">{{ errorMsg }}</p>
      <div class="dlg-acts">
        <button type="button" class="btn" @click="close">{{ t('common.cancel') }}</button>
        <button
          type="button"
          class="btn grant"
          :disabled="busy || !hasController || !controllerId || !effectiveTarget"
          data-testid="delegate-submit"
          @click="submit"
        >
          {{ t('authz.delegate.submit') }}
        </button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.dlg-scrim {
  position: fixed;
  inset: 0;
  z-index: var(--z-dialog);
  background: rgba(var(--mask-rgb), 0.32);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 16px;
}
.dlg-box {
  width: 440px;
  max-width: 100%;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 20px 22px 22px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
  max-height: 90vh;
  overflow-y: auto;
}
.dlg-head {
  display: flex;
  align-items: flex-start;
}
.dlg-title {
  font-size: 16px;
  font-weight: 600;
  color: var(--ink);
}
.dlg-x {
  margin-left: auto;
  font-size: 20px;
  line-height: 1;
  color: var(--ink-faint);
  background: none;
  border: none;
  cursor: pointer;
}
.dlg-sub {
  font-size: 12.5px;
  color: var(--ink-2);
  margin: 6px 0 15px;
  line-height: 1.55;
}
.field {
  margin-bottom: 14px;
}
.label {
  font-size: 11.5px;
  color: var(--ink-faint);
  margin-bottom: 6px;
}
.picker-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
  max-height: 180px;
  overflow-y: auto;
}
.picker-row {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  text-align: left;
  border: 1px solid var(--line);
  border-radius: 9px;
  padding: 9px 12px;
  background: var(--paper-2);
  cursor: pointer;
  font-family: inherit;
}
.picker-row:hover {
  background: var(--paper-3);
}
.picker-row.on {
  border-color: var(--azure-soft);
  background: var(--azure-wash);
}
.picker-row .mono {
  font-family: var(--mono);
  font-size: 12.5px;
  color: var(--ink);
}
.dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex: none;
  background: var(--teal);
}
.dot.off {
  background: var(--ink-faint);
}
.empty {
  font-size: 12.5px;
  color: var(--ink-faint);
  border: 1px dashed var(--line);
  border-radius: 9px;
  padding: 10px 12px;
}
.seg {
  display: inline-flex;
  background: var(--paper-3);
  border-radius: 9px;
  padding: 3px;
  gap: 3px;
}
.seg-opt {
  font-size: 12px;
  padding: 5px 13px;
  border-radius: 7px;
  color: var(--ink-2);
  cursor: pointer;
  white-space: nowrap;
  background: none;
  border: none;
  font-family: inherit;
}
.seg-opt.on {
  background: var(--paper-2);
  color: var(--ink);
  box-shadow: 0 1px 2px rgba(var(--shadow-rgb), 0.08);
  font-weight: 600;
}
.scope-row {
  display: flex;
  align-items: center;
  gap: 8px;
  border: 1px solid var(--line-2);
  border-radius: 9px;
  padding: 9px 12px;
  background: var(--paper);
  font-size: 12.5px;
  color: var(--ink-2);
}
.scope-k {
  margin-left: auto;
  font-size: 11px;
  color: var(--ink-faint);
}
/* 长期项如实预警（尽提醒义务，design）：牵丝金细线左条，不平铺。 */
.note {
  font-size: 11.5px;
  color: var(--ink-faint);
  margin: 2px 0 0;
  border-left: 2px solid var(--gold-line);
  padding-left: 9px;
  line-height: 1.55;
}
.dlg-err {
  font-size: 12px;
  color: var(--vermilion);
  margin: 10px 0 0;
}
.dlg-acts {
  display: flex;
  gap: 10px;
  justify-content: flex-end;
  margin-top: 18px;
}
.btn {
  font-size: 12.5px;
  font-family: inherit;
  border-radius: 8px;
  padding: 7px 14px;
  border: 1px solid var(--line);
  background: var(--paper-2);
  color: var(--ink-2);
  cursor: pointer;
}
.btn:hover {
  background: var(--paper-3);
}
.btn.grant {
  border-color: var(--azure-soft);
  color: var(--on-accent);
  background: var(--azure);
}
.btn.grant:hover {
  background: var(--azure-strong);
}
.btn:disabled {
  opacity: 0.55;
  cursor: default;
}
</style>
