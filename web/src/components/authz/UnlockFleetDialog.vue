<script setup lang="ts">
// 全机群解锁对话框（design）：范围（全机群）+ 时长 seg。**门内无命令**——预授权授的是
// 「哪一层·多久」，不是某条命令（design 核心原则）。提交经 authz.unlockFleet → guardedFetch 触发操作密码门
//（全局 OpPasswordDialog，6 格点阵），通过后设 ④全机群解锁。范围与命令彻底分开是与「单事件卡」的关键分野。
import { ref } from 'vue'
import { t, type MessageKey } from '../../i18n'
import { useAuthzStore } from '../../stores/authz'

const props = defineProps<{ open: boolean }>()
const emit = defineEmits<{ (e: 'close'): void }>()

const authz = useAuthzStore()

// 时长选项（秒）：1 小时 / 8 小时 / 直到锁定（0 = 无 expiry）。用户自选、不强制封顶（design）。
const DURATIONS: { key: MessageKey; seconds: number }[] = [
  { key: 'authz.dur.1h', seconds: 3600 },
  { key: 'authz.dur.8h', seconds: 28800 },
  { key: 'authz.dur.untilLock', seconds: 0 },
]
const selected = ref(DURATIONS[0].seconds)
const busy = ref(false)
const errorMsg = ref('')

async function submit() {
  if (busy.value) return
  busy.value = true
  errorMsg.value = ''
  try {
    await authz.unlockFleet(selected.value)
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
  <div v-if="props.open" class="dlg-scrim" @click.self="close">
    <div class="dlg-box" role="dialog" aria-modal="true" data-testid="unlock-fleet-dialog">
      <div class="dlg-head">
        <span class="dlg-title">{{ t('authz.unlock.title') }}</span>
        <button type="button" class="dlg-x" :aria-label="t('common.close')" @click="close">×</button>
      </div>
      <p class="dlg-sub">{{ t('authz.unlock.sub') }}</p>
      <!-- 门内只有范围 + 时长，无命令（design 核心原则）。 -->
      <div class="ctx">
        <div class="ctx-row">
          <span class="ctx-k">{{ t('authz.unlock.scope') }}</span>
          <span class="ctx-v mono">{{ t('authz.unlock.scopeVal') }}</span>
        </div>
        <div class="ctx-row">
          <span class="ctx-k">{{ t('authz.unlock.duration') }}</span>
          <span class="seg" role="radiogroup">
            <button
              v-for="d in DURATIONS"
              :key="d.key"
              type="button"
              class="seg-opt"
              :class="{ on: selected === d.seconds }"
              role="radio"
              :aria-checked="selected === d.seconds"
              @click="selected = d.seconds"
            >
              {{ t(d.key) }}
            </button>
          </span>
        </div>
      </div>
      <p v-if="errorMsg" class="dlg-err" role="alert">{{ errorMsg }}</p>
      <div class="dlg-acts">
        <button type="button" class="btn" @click="close">{{ t('common.cancel') }}</button>
        <button type="button" class="btn pri" :disabled="busy" data-testid="unlock-submit" @click="submit">
          {{ t('authz.unlock.submit') }}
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
  width: 420px;
  max-width: 100%;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 20px 22px 22px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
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
  font-size: 13px;
  color: var(--ink-2);
  line-height: 1.6;
  margin: 6px 0 14px;
}
.ctx {
  border: 1px solid var(--line);
  background: var(--paper);
  border-radius: 9px;
  padding: 12px 14px;
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.ctx-row {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 12.5px;
  flex-wrap: wrap;
}
.ctx-k {
  color: var(--ink-faint);
}
.ctx-v {
  margin-left: auto;
  color: var(--ink-2);
}
.mono {
  font-family: var(--mono);
}
.seg {
  margin-left: auto;
  display: inline-flex;
  background: var(--paper-3);
  border-radius: 9px;
  padding: 3px;
  gap: 3px;
}
.seg-opt {
  font-size: 12px;
  padding: 5px 12px;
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
.dlg-err {
  font-size: 12px;
  color: var(--vermilion);
  margin: 12px 0 0;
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
.btn.pri {
  border-color: var(--azure-soft);
  color: var(--on-accent);
  background: var(--azure);
}
.btn.pri:hover {
  background: var(--azure-strong);
}
.btn:disabled {
  opacity: 0.55;
  cursor: default;
}
</style>
