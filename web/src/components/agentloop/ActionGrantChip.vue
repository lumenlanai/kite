<script setup lang="ts">
// 行动页头用徽标展示主对话开新成员前是否需要用户批准。
// 「开成员前：不用问我」点开看说明与「改回逐个问我」；「开成员前：先问我」点一下直接打开确认框。
// 它只回答要不要先问你，不带数字——同时最多几路是旁边另一枚徽标（ActionConcurrencyChip）。行动结束自动失效；改回立即生效。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import ConfirmDialog from '../ConfirmDialog.vue'
import AnchoredPopover from '../AnchoredPopover.vue'
import ActionDefaultsSave from './ActionDefaultsSave.vue'
import { startVisiblePoll } from '../../util/visiblePoll'
import { actionGrantErrorText, getActionGrant, grantActionDispatch, revokeActionGrant, type ActionGrantView } from '../../api/actionGrant'
import { actionGrantMessages } from '../../i18n/actionGrant'
import { locale } from '../../i18n'

const props = defineProps<{ taskId: string; memberCount?: number }>()

const words = computed(() => actionGrantMessages[locale.value])
const grant = ref<ActionGrantView | null>(null)
const busy = ref(false)
const error = ref('')
const dialog = ref(false)
let stopPoll: (() => void) | undefined
let seq = 0

async function load() {
  const mine = ++seq
  try {
    const next = await getActionGrant(props.taskId)
    if (mine === seq) grant.value = next
  } catch {
    /* 读不到就保持原样，下一轮再试 */
  }
}

onMounted(() => {
  void load()
  // 主对话每派一个，剩余个数就少一个：成员数变化时立刻读一次；别处的改动每 60 秒兜底读一次，
  // 页面在后台时不读，回到前台补读一次。
  stopPoll = startVisiblePoll(() => void load(), 60_000)
})
onBeforeUnmount(() => stopPoll?.())
watch(() => props.taskId, () => {
  grant.value = null
  void load()
})
watch(() => props.memberCount, () => void load())

const chipText = computed(() => (grant.value ? words.value.chip : words.value.chipOff))

// 说明浮层由 AnchoredPopover 承载：Esc、点外面、滚动即收，焦点回到徽标；靠右 / 窄屏时它自己夹进视口。
const popOpen = ref(false)
const pill = ref<HTMLButtonElement | null>(null)
function closePop() {
  popOpen.value = false
}
function onPill() {
  if (!grant.value) return openDialog()
  if (popOpen.value) return closePop()
  error.value = ''
  popOpen.value = true
}

async function revoke() {
  if (busy.value) return
  busy.value = true
  error.value = ''
  try {
    await revokeActionGrant(props.taskId)
    seq++
    grant.value = null
    closePop()
  } catch (e) {
    error.value = actionGrantErrorText(e)
  } finally {
    busy.value = false
  }
}

async function confirmGrant() {
  if (busy.value) return
  busy.value = true
  error.value = ''
  try {
    const next = await grantActionDispatch(props.taskId, {})
    seq++
    grant.value = next
    dialog.value = false
  } catch (e) {
    error.value = actionGrantErrorText(e)
  } finally {
    busy.value = false
  }
}

function openDialog() {
  error.value = ''
  dialog.value = true
}
</script>

<template>
  <div class="agc" data-testid="action-grant">
    <button
      ref="pill"
      type="button"
      class="agc-pill"
      :class="{ on: !!grant }"
      :title="grant ? words.chipTitle : words.grantTitle"
      :aria-expanded="grant ? popOpen : undefined"
      :aria-haspopup="grant ? 'dialog' : undefined"
      :data-testid="grant ? 'action-grant-state' : 'action-grant-open'"
      @click="onPill"
    >
      <i class="wb-ico" :style="`--src: url(/icons/wb/${grant ? 'shield-check' : 'shield'}.svg)`" aria-hidden="true"></i>
      <span class="agc-pill-t">{{ chipText }}</span>
    </button>
    <AnchoredPopover :open="popOpen && !!grant" :anchor="pill" :width="300" :label="chipText" testid="action-grant-pop" @close="closePop">
      <div class="agc-pop">
        <p>{{ words.chipTitle }}</p>
        <p v-if="error" class="agc-err" role="alert" data-testid="action-grant-error">{{ error }}</p>
        <div class="agc-pop-r">
          <button type="button" class="agc-link" @click="closePop()">{{ words.close }}</button>
          <button type="button" class="agc-link" :disabled="busy" data-testid="action-grant-revoke" @click="revoke">
            {{ busy ? words.revoking : words.revoke }}
          </button>
        </div>
        <ActionDefaultsSave :task-id="taskId" mode="auto" />
      </div>
    </AnchoredPopover>
    <ConfirmDialog
      :open="dialog"
      :title="words.grantDialogTitle"
      :message="words.grantDialogBody"
      :confirm-label="busy ? words.granting : words.grantConfirm"
      :cancel-label="words.grantCancel"
      :busy="busy"
      @confirm="confirmGrant"
      @cancel="dialog = false"
    >
      <p v-if="error" class="agc-err" role="alert" data-testid="action-grant-dialog-error">{{ error }}</p>
    </ConfirmDialog>
  </div>
</template>

<style scoped>
.agc { position: relative; flex: none; display: inline-flex; min-width: 0; }
/* 确认框挂在页头的元信息行里，要把那一行的「不换行」截断挡在框外，说明文字才能正常折行（不留孤字）。 */
.agc :deep(.cd-box) { white-space: normal; }
.agc :deep(.cd-message) { text-wrap: pretty; line-break: strict; }
.agc-pill {
  display: inline-flex; align-items: center; gap: 4px; height: 20px; box-sizing: border-box; padding: 0 7px 0 5px;
  font: inherit; font-size: 11.5px; line-height: 1; white-space: nowrap; color: var(--ink-faint);
  border: 1px solid var(--line); border-radius: 10px; background: none; cursor: pointer;
}
.agc-pill .wb-ico { width: 12px; height: 12px; }
.agc-pill.on { color: var(--teal-ink, var(--teal)); border-color: color-mix(in srgb, var(--teal) 40%, transparent); background: color-mix(in srgb, var(--teal) 8%, transparent); }
.agc-pill:hover { color: var(--azure); border-color: var(--azure-soft); }
.agc-pill:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
/* 外壳（圆角 / 描边 / 阴影 / 落位 / 层级）由 AnchoredPopover 给；这里只管里面的排版。 */
.agc-pop { padding: 4px 6px; font-size: 12.5px; color: var(--ink-2); white-space: normal; }
.agc-pop p { margin: 0 0 6px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.agc-pop-r { display: flex; justify-content: flex-end; gap: 14px; }
.agc-link {
  font: inherit;
  font-size: 12px;
  color: var(--azure);
  background: none;
  border: 0;
  padding: 2px 0;
  cursor: pointer;
}
.agc-link:hover:not(:disabled) { text-decoration: underline; }
.agc-link:disabled { cursor: progress; opacity: 0.7; }
.agc-link:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; border-radius: 6px; }
.agc-err { color: var(--danger, #d24); margin: 0; }
</style>
