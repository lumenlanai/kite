<script setup lang="ts">
// 成员动态的提醒设置：修改类交互一律弹框，不在面板里撑开一张表单。
import { computed, onMounted, ref } from 'vue'
import { locale } from '../../i18n'
import { memberKinds, setMemberEvents, type MemberKind, type MemberPrefs } from '../../api/memberEvents'
import { memberEventsMessages } from '../../i18n/memberEvents'

const props = defineProps<{ prefs: MemberPrefs; label: (kind: MemberKind) => string }>()
const emit = defineEmits<{ close: []; saved: [MemberPrefs] }>()
const words = computed(() => memberEventsMessages[locale.value])
const draft = ref<MemberPrefs>({ ...props.prefs, events: [...props.prefs.events] })
const saving = ref(false)
const failed = ref(false)
const dialog = ref<HTMLDialogElement>()

onMounted(() => dialog.value?.showModal?.())

async function save() {
  if (saving.value) return
  saving.value = true
  failed.value = false
  const value = { ...draft.value, events: [...draft.value.events] }
  try {
    await setMemberEvents(value)
    emit('saved', value)
  } catch {
    failed.value = true
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <Teleport to="body">
    <dialog ref="dialog" class="me-settings" aria-labelledby="me-settings-title" data-testid="member-events-settings" @cancel.prevent="!saving && emit('close')">
      <form @submit.prevent="save">
        <h2 id="me-settings-title">{{ words.settingsTitle }}</h2>
        <p class="me-lead">{{ words.settingsLead }}</p>
        <fieldset class="me-kinds">
          <label v-for="kind in memberKinds" :key="kind" class="me-check">
            <input v-model="draft.events" type="checkbox" :value="kind" />
            <span>{{ label(kind) }}</span>
          </label>
        </fieldset>
        <label class="me-num">
          <span>{{ words.interval }}</span>
          <input v-model.number="draft.intervalSeconds" type="number" min="0" max="3600" required />
        </label>
        <label class="me-num">
          <span>{{ words.stalled }}</span>
          <input v-model.number="draft.stalledSeconds" type="number" min="120" max="86400" required />
        </label>
        <p class="me-hint">{{ words.hint }}</p>
        <p v-if="failed" class="me-error" role="alert">{{ words.saveError }}</p>
        <div class="me-actions">
          <button type="button" class="ghost" :disabled="saving" @click="emit('close')">{{ words.cancel }}</button>
          <button type="submit" class="primary" :disabled="saving">{{ words.save }}</button>
        </div>
      </form>
    </dialog>
  </Teleport>
</template>

<style scoped>
.me-settings {
  margin: auto;
  box-sizing: border-box;
  width: min(440px, calc(100vw - 24px));
  max-height: calc(100dvh - 32px);
  overflow: auto;
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 22px;
  background: var(--paper);
  color: var(--ink);
}
.me-settings::backdrop { background: #0008; }
h2 { margin: 0 0 6px; font-size: 16px; }
.me-lead, .me-hint { margin: 0 0 14px; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); }
.me-hint { margin-top: 2px; }
.me-kinds { display: grid; grid-template-columns: repeat(auto-fill, minmax(130px, 1fr)); gap: 8px 12px; margin: 0 0 16px; padding: 0; border: 0; }
.me-check { display: flex; align-items: center; gap: 8px; font-size: 13px; cursor: pointer; }
.me-num { display: flex; flex-direction: column; gap: 6px; margin-bottom: 12px; font-size: 12.5px; color: var(--ink-2); }
.me-num input {
  box-sizing: border-box;
  width: 140px;
  max-width: 100%;
  height: 32px;
  padding: 0 10px;
  font: inherit;
  font-size: 13px;
  color: var(--ink);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 7px;
}
.me-error { margin: 0 0 10px; font-size: 12.5px; color: var(--verm-ink); }
.me-actions { display: flex; justify-content: flex-end; gap: 8px; margin-top: 8px; }
.me-actions button {
  font: inherit;
  font-size: 12.5px;
  font-weight: 600;
  padding: 6px 14px;
  border-radius: 7px;
  cursor: pointer;
}
.me-actions .primary { border: 1px solid var(--azure); background: var(--azure); color: var(--on-accent); }
.me-actions .ghost { border: 1px solid var(--line); background: none; color: var(--ink-2); font-weight: 500; }
.me-actions button:disabled { opacity: 0.6; cursor: default; }
</style>
