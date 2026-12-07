<script setup lang="ts">
// 「改名」弹框（牵线续接 · 行动可改名、可补代号）：任何行动都能改名，含已结束的。
// 带代号的行动改的是代号（旧代号 30 天内仍能找到这条行动）；普通行动改的是名称，还可以勾「设为代号」——
// 设了代号，行动不换、正在做的对话不中断，往后能按代号找回、换电脑接着做、分路派对话。
// 保存失败（撞名、别处刚改过）就在弹框里说清，输入不丢；成功后上层刷新，列表、标签、通知里立即显示新名称。
// 还没有行动的对话（用户直接开的会话）传 sessionId、不传 taskId：只有「起代号」一种用法，没有「设为代号」那个勾选。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { checkCodename, nameSessionCodename, renameAction, type CodenameCheck, type RenameResult } from '../../api/actionDossier'
import { actionErrorCode, actionErrorText } from '../../util/actionCodenameError'
import { toastSuccess } from '../../composables/useToast'
import { t } from '../../i18n'
// 说明里用 | 圈出的那一段不拆行（「换一台电脑」不会一半在行尾、一半在下一行）。
const upgradeHintParts = computed(() => t('actionNav.upgrade.hint').split('|'))

const props = defineProps<{
  taskId?: string
  /** 没有 taskId 时按对话起代号。 */
  sessionId?: string
  /** 此刻的名字：带代号的行动 = 代号，普通行动 = 名称。 */
  current: string
  /** 带代号的行动：改的是代号。 */
  hasCodename: boolean
  /** 带代号行动的档案修订号（并发保护）。 */
  revision?: number
  /** 轻量行动升级为代号行动：只有「起代号」一种用法，没有「设为代号」那个勾选。 */
  upgrade?: boolean
}>()
const emit = defineEmits<{ close: []; renamed: [RenameResult] }>()

const NAME_MAX = 60
const CODENAME_MAX = 12

const dialog = ref<HTMLDialogElement>()
const input = ref<HTMLInputElement>()
// 升级时输入框从空白开始：此刻的名字是对话标题，不是代号。
const name = ref(props.upgrade ? '' : props.current)
const sessionMode = computed(() => !props.taskId && !!props.sessionId)
const asCodename = ref(sessionMode.value || !!props.upgrade)
const saving = ref(false)
const errorText = ref('')
const check = ref<CodenameCheck | null>(null)
// 打开那一刻看到的名字：普通行动按它防并发（别处刚改过会得到「刚改过」，而不是静默盖掉）。
const openedWith = props.current

const codenameMode = computed(() => props.hasCodename || asCodename.value)
const limit = computed(() => (codenameMode.value ? CODENAME_MAX : NAME_MAX))
const trimmed = computed(() => name.value.trim())
const changed = computed(() => (props.hasCodename ? trimmed.value !== props.current : asCodename.value || trimmed.value !== props.current))
const blocked = computed(() => codenameMode.value && changed.value && check.value?.valid === false)
const canSave = computed(() => !!trimmed.value && changed.value && !blocked.value && !saving.value)

let seq = 0
let timer = 0
watch([name, codenameMode], () => {
  window.clearTimeout(timer)
  check.value = null
  errorText.value = ''
  const value = trimmed.value
  if (!codenameMode.value || !value || value === props.current) return
  const mine = ++seq
  timer = window.setTimeout(async () => {
    try {
      const res = await checkCodename(value)
      if (mine === seq) check.value = res
    } catch {
      // 查不到不拦着：保存时服务端还会查一遍。
    }
  }, 300)
})
onBeforeUnmount(() => window.clearTimeout(timer))

const note = computed(() => {
  const c = check.value
  if (!c || !codenameMode.value || !changed.value) return ''
  if (c.valid) return t('actionCodename.compose.available')
  if (c.error === 'codename_taken') return t('actionCodename.compose.taken', { name: c.codename || trimmed.value })
  return t('actionCodename.compose.invalid')
})

async function save() {
  if (!canSave.value) return
  saving.value = true
  errorText.value = ''
  try {
    const res = sessionMode.value
      ? await nameSessionCodename(props.sessionId!, trimmed.value)
      : await renameAction(props.taskId!, {
        name: trimmed.value,
        ...(asCodename.value && !props.hasCodename ? { asCodename: true } : {}),
        ...(props.hasCodename ? (props.revision != null ? { expectedRevision: props.revision } : {}) : { expectedTitle: openedWith }),
      })
    if (res.changed) toastSuccess(t(res.promoted ? 'actionCodename.rename.doneCodename' : 'actionCodename.rename.done', { name: res.codename || res.title }))
    emit('renamed', res)
  } catch (e) {
    errorText.value = actionErrorText(e, 'actionCodename.rename.failed')
    // 别处刚改过：把现状交给上层刷新，弹框里的输入留着。
    if (actionErrorCode(e) === 'conflict') emit('renamed', { id: props.taskId ?? '', title: props.current, state: 'active', dossierRevision: props.revision ?? 0, changed: false })
  } finally {
    saving.value = false
  }
}

function onKeydown(ev: KeyboardEvent) {
  if (ev.key === 'Escape' && !saving.value) emit('close')
}
onMounted(() => {
  dialog.value?.showModal()
  input.value?.focus()
  input.value?.select()
  window.addEventListener('keydown', onKeydown)
})
onBeforeUnmount(() => window.removeEventListener('keydown', onKeydown))
</script>

<template>
  <Teleport to="body">
    <dialog ref="dialog" class="arn" role="dialog" aria-modal="true" aria-labelledby="arn-title" data-testid="action-rename-dialog" @cancel.prevent>
      <form class="arn-form" @submit.prevent="save">
        <header class="arn-head">
          <h2 id="arn-title">{{ upgrade ? t('actionNav.upgrade.title') : sessionMode ? t('actionCodename.rename.titleSession') : hasCodename ? t('actionCodename.rename.titleCodename') : t('actionCodename.rename.title') }}</h2>
          <button type="button" class="arn-x" :aria-label="t('actionCodename.cancel')" :disabled="saving" @click="emit('close')">×</button>
        </header>

        <div class="arn-body">
          <label class="arn-f">
            <span>{{ codenameMode ? t('actionCodename.rename.labelCodename') : t('actionCodename.rename.labelName') }}</span>
            <input ref="input" v-model="name" type="text" :maxlength="limit" autocomplete="off" spellcheck="false" data-testid="arn-input" />
          </label>
          <p v-if="note" class="arn-note" :class="{ bad: check && !check.valid }" role="status" data-testid="arn-note">{{ note }}</p>
          <p v-else-if="upgrade" class="arn-faint" data-testid="arn-upgrade-hint"><template v-for="(part, i) in upgradeHintParts" :key="i"><span v-if="i % 2" class="arn-nw">{{ part }}</span><template v-else>{{ part }}</template></template></p>
          <p v-else-if="sessionMode" class="arn-faint" data-testid="arn-session-hint">{{ t('actionCodename.rename.sessionHint') }}</p>
          <p v-else-if="hasCodename" class="arn-faint" data-testid="arn-alias">{{ t('actionCodename.rename.aliasHint') }}</p>

          <label v-if="!hasCodename && !sessionMode && !upgrade" class="arn-opt" data-testid="arn-as-codename-row">
            <input v-model="asCodename" type="checkbox" data-testid="arn-as-codename" />
            <span class="arn-opt-t">
              <b>{{ t('actionCodename.rename.asCodename') }}</b>
              <small>{{ t('actionCodename.rename.asCodenameHint') }}</small>
            </span>
          </label>

          <p v-if="errorText" class="arn-err" role="alert" data-testid="arn-error">{{ errorText }}</p>
        </div>

        <footer class="arn-foot">
          <button type="button" class="arn-btn" :disabled="saving" @click="emit('close')">{{ t('actionCodename.cancel') }}</button>
          <button type="submit" class="arn-btn primary" :disabled="!canSave" data-testid="arn-save">{{ saving ? t('actionCodename.rename.saving') : upgrade ? t('actionNav.upgrade.save') : t('actionCodename.rename.save') }}</button>
        </footer>
      </form>
    </dialog>
  </Teleport>
</template>

<style scoped>
.arn {
  margin: auto; box-sizing: border-box; width: min(460px, calc(100vw - 24px)); padding: 0; border: 1px solid var(--line); border-radius: 14px;
  background: var(--paper); color: var(--ink); overflow: hidden; animation: arn-pop .26s cubic-bezier(.22, 1, .36, 1) both;
}
.arn:not([open]) { display: none; }
.arn:focus { outline: none; }
.arn::backdrop { background: rgba(8, 12, 20, .5); animation: arn-fade .2s ease both; }
.arn-form { display: flex; flex-direction: column; }
.arn-head { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 16px 18px 10px 22px; }
.arn-head h2 { margin: 0; font-size: 18px; font-weight: 700; letter-spacing: .01em; }
.arn-x { flex: none; width: 28px; height: 28px; border: 0; border-radius: 8px; background: none; color: var(--ink-faint); font-size: 20px; line-height: 1; cursor: pointer; transition: background .15s, color .15s; }
.arn-x:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.arn-body { padding: 4px 22px 14px; }
.arn-f { display: flex; flex-direction: column; gap: 6px; font-size: 12px; color: var(--ink-2); }
.arn-f input { box-sizing: border-box; width: 100%; padding: 9px 11px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2); color: var(--ink); font: inherit; font-size: 14px; }
.arn-f input:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.arn-note { margin: 8px 0 0; color: var(--teal-ink); font-size: 12.5px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.arn-note.bad { color: var(--verm-ink); }
.arn-nw { white-space: nowrap; }
.arn-faint { margin: 8px 0 0; color: var(--ink-faint); font-size: 12.5px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.arn-opt { display: flex; align-items: flex-start; gap: 10px; margin-top: 14px; padding: 11px 12px; border: 1px solid var(--line-2); border-radius: 10px; background: var(--paper-3); cursor: pointer; }
.arn-opt input { flex: none; margin: 3px 0 0; width: 15px; height: 15px; accent-color: var(--azure); cursor: pointer; }
.arn-opt-t { display: flex; flex-direction: column; gap: 3px; min-width: 0; }
.arn-opt-t b { font-size: 13px; font-weight: 600; }
.arn-opt-t small { color: var(--ink-2); font-size: 12px; line-height: 1.65; text-wrap: pretty; line-break: strict; }
.arn-err { margin: 10px 0 0; color: var(--verm-ink); font-size: 12.5px; line-height: 1.6; }
.arn-foot { display: flex; justify-content: flex-end; gap: 8px; padding: 12px 22px 16px; border-top: 1px solid var(--line-2); }
.arn-btn { font: inherit; font-size: 13px; padding: 8px 14px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2); color: var(--ink); cursor: pointer; transition: border-color .18s, transform .18s; }
.arn-btn:hover:not(:disabled) { border-color: var(--azure); color: var(--azure); }
.arn-btn:active:not(:disabled) { transform: scale(.97); }
.arn-btn:disabled { opacity: .55; cursor: default; }
.arn-btn.primary { background: var(--azure); border-color: var(--azure); color: var(--on-accent); font-weight: 600; }
.arn-btn.primary:disabled { opacity: 1; background: var(--paper-3); border-color: var(--line); color: var(--ink-faint); }
.arn-btn.primary:hover:not(:disabled) { background: var(--azure-strong); color: var(--on-accent); }
@keyframes arn-pop { from { opacity: 0; transform: translateY(8px) scale(.98); } to { opacity: 1; transform: none; } }
@keyframes arn-fade { from { opacity: 0; } to { opacity: 1; } }
@media (prefers-reduced-motion: reduce) { .arn, .arn::backdrop { animation: none; } }
</style>
