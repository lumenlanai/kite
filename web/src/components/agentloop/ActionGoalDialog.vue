<script setup lang="ts">
// 「查看目标」弹框（牵线 J4）：简介一行、目标全文（Markdown，长文在卡内滚动，标题固定）、已定稿的文件、
// 相关的项目管理应用 / 文档应用、启动步骤。修改也在这里：没定稿的直接改，定稿过的要再确认一次。
//
// 修改的并发口径（评审 M4 / 复审 R1、R2）：目标原文与它对应的档案修订号是一对——读正文之前先记下当时的修订号，
// 点「修改」用的是这一对，不拿实时的新修订号去配旧正文（那会让服务端的校验形同虚设、静默盖掉别人的改动）。
// 档案推进了而弹框没在编辑：重读正文，读成功之前不给修改。保存冲突时重读：只有「读成功、且目标和简介都没被动过」
// 才用新修订号自动重提一次；变了就如实说，把你改的留在输入框里并给出别处的最新内容；读不到就说读不到，不提交。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import EcoJump from '../EcoJump.vue'
import { ecoProductUrl } from '../../api/config'
import { getDossier, patchDossier, readDoc, type DossierOp, type DossierView } from '../../api/actionDossier'
import { actionErrorCode, actionErrorText } from '../../util/actionCodenameError'
import { t, locale } from '../../i18n'
import { registeredAppName } from '../../i18n/ecoApps'

const props = defineProps<{ dossier: DossierView }>()
const emit = defineEmits<{ close: []; changed: [] }>()

const GOAL_PATH = '目标.md' // i18n-allow: 档案里固定的文件名（relay 与智能体约定），不是界面文案
const STEPS_PATH = '启动步骤.md' // i18n-allow: 同上，档案里固定的文件名
// 网页提交的请求体上限是 4 MB：目标超过这么长就只许看、不许改，免得改一个字、把后半段截掉。
const EDIT_MAX_CHARS = 1_000_000
const READ_CHUNK = 60_000

const dialog = ref<HTMLDialogElement>()
const goal = ref('')
const goalTotal = ref(0)
const steps = ref('')
const loading = ref(true)
const loadFailed = ref(false)
const editing = ref(false)
const draftBrief = ref('')
const draftGoal = ref('')
const confirmFinal = ref(false)
const saving = ref(false)
const errorText = ref('')
// 目标原文是在档案修订号 loadedRev 时（或之后）读到的：读之前先记，所以正文只会比这个修订号新、不会旧。
const loadedRev = ref(0)
let loadSeq = 0
// 点「修改」那一刻的基线。
const baseRev = ref(0)
const baseGoal = ref('')
const baseBrief = ref('')
const latestGoal = ref('')

const action = computed(() => props.dossier.action)
const goalDoc = computed(() => props.dossier.keyDocs.find((d) => d.path === GOAL_PATH))
const goalFinal = computed(() => !!goalDoc.value?.finalizedAt)
const goalTooLong = computed(() => goalTotal.value > EDIT_MAX_CHARS)
const finalFiles = computed(() => props.dossier.keyDocs.filter((d) => d.finalizedAt))
const hasSteps = computed(() => props.dossier.keyDocs.some((d) => d.path === STEPS_PATH))
const links = computed(() =>
  props.dossier.refs
    .map((r) => {
      if (r.kind.startsWith('robin')) return { key: r.kind + r.ref, productName: registeredAppName('robin', locale.value), href: ecoProductUrl('robin') }
      if (r.kind === 'deerlight_doc') return { key: r.kind + r.ref, productName: registeredAppName('deerlight', locale.value), href: ecoProductUrl('deerlight') }
      return null
    })
    // 这个部署没有配某个产品的地址（空串）：不出这个入口，也不让「相关链接」标题孤零零留着。
    .filter((x): x is NonNullable<typeof x> => !!x && !!x.href),
)
// 同一个产品只放一个入口，不要一串重复的按钮。
const uniqueLinks = computed(() => {
  const seen = new Set<string>()
  return links.value.filter((l) => (seen.has(l.productName) ? false : (seen.add(l.productName), true)))
})

function dateText(iso?: string): string {
  if (!iso) return ''
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  return d.toLocaleDateString(locale.value === 'en' ? 'en-US' : 'zh-CN', { month: 'long', day: 'numeric' })
}

// 把一个文件读全：服务端一段最多 60000 字，看到截断就接着读，直到读完或超过能改的上限（不静默丢后半段）。
// 后面几段固定在第一段读到的版本上，中途别处写了新版本也不会把两个版本拼成一份。
async function readWhole(path: string): Promise<{ text: string; total: number }> {
  let text = ''
  let offset = 0
  let total = 0
  let version: number | undefined
  for (;;) {
    const part = await readDoc(action.value.id, path, { offset, limit: READ_CHUNK, version })
    if (version == null && part.version) version = part.version
    text += part.text
    total = part.totalRunes
    if (!part.truncated || part.nextOffset == null || total > EDIT_MAX_CHARS) break
    offset = part.nextOffset
  }
  return { text, total }
}

async function load() {
  const mine = ++loadSeq
  const rev = action.value.dossierRevision
  loading.value = true
  loadFailed.value = false
  try {
    let g = { text: '', total: 0 }
    let st = steps.value
    const jobs: Promise<unknown>[] = []
    if (goalDoc.value) jobs.push(readWhole(GOAL_PATH).then((r) => { g = r }))
    if (hasSteps.value) jobs.push(readDoc(action.value.id, STEPS_PATH, { limit: 30000 }).then((d) => { st = d.text }))
    await Promise.all(jobs)
    if (mine !== loadSeq) return
    goal.value = g.text
    goalTotal.value = g.total
    steps.value = st
    loadedRev.value = rev
  } catch {
    if (mine === loadSeq) loadFailed.value = true
  } finally {
    if (mine === loadSeq) loading.value = false
  }
}

// 档案被别处推进了：没在编辑就重读正文，读成功之前「修改」不可点；编辑中的基线不动，保存时由服务端校验。
watch(() => props.dossier.action.dossierRevision, () => { if (!editing.value) void load() })

function startEdit() {
  baseRev.value = loadedRev.value
  baseGoal.value = goal.value
  baseBrief.value = action.value.brief ?? ''
  draftBrief.value = baseBrief.value
  draftGoal.value = goal.value
  confirmFinal.value = false
  errorText.value = ''
  latestGoal.value = ''
  editing.value = true
}

const changedBrief = computed(() => draftBrief.value.trim() !== baseBrief.value.trim())
const changedGoal = computed(() => draftGoal.value !== baseGoal.value)

function buildOps(): DossierOp[] {
  const ops: DossierOp[] = []
  if (changedBrief.value) ops.push({ op: 'set_brief', text: draftBrief.value.trim() })
  if (changedGoal.value) ops.push({ op: 'set_goal', text: draftGoal.value })
  return ops
}

// userConfirmed：只在用户点了「确认修改」之后才为真；没定稿时不预先带，服务端说要确认再问（评审 L1）。
async function save(userConfirmed = false) {
  if (saving.value || (!changedBrief.value && !changedGoal.value)) return
  if (changedGoal.value && goalFinal.value && !userConfirmed) {
    confirmFinal.value = true
    return
  }
  saving.value = true
  errorText.value = ''
  try {
    await submit(baseRev.value, userConfirmed)
  } catch (e) {
    await onSaveError(e, userConfirmed)
  } finally {
    saving.value = false
  }
}

async function submit(rev: number, confirmed: boolean) {
  await patchDossier(action.value.id, rev, buildOps(), confirmed)
  editing.value = false
  confirmFinal.value = false
  emit('changed')
  await new Promise((r) => setTimeout(r, 0))
  await load()
}

async function onSaveError(e: unknown, userConfirmed: boolean) {
  const code = actionErrorCode(e)
  if (code === 'confirmation_required') {
    // 服务端那边这份目标已经定稿了（我们看到的还没有）：问一次再提交。
    confirmFinal.value = true
    return
  }
  confirmFinal.value = false
  if (code !== 'conflict') {
    errorText.value = code ? actionErrorText(e, 'actionCodename.goal.saveFailed') : t('actionCodename.goal.saveFailed')
    return
  }
  // 冲突：重读最新的档案与目标原文。
  try {
    const fresh = await getDossier(action.value.id)
    const latest = await readLatestGoal(fresh)
    const freshBrief = fresh.action.brief ?? ''
    const sameGoal = latest.text === baseGoal.value
    const sameBrief = freshBrief.trim() === baseBrief.value.trim()
    if (sameGoal && sameBrief) {
      // 别处只是推进了修订号（改了别的文件）：我们改的那几处没人动过，用新修订号再提一次。
      await submit(fresh.action.dossierRevision, userConfirmed)
      return
    }
    baseRev.value = fresh.action.dossierRevision
    baseGoal.value = latest.text
    baseBrief.value = freshBrief
    latestGoal.value = latest.text
    emit('changed')
    errorText.value = t('actionCodename.goal.conflict')
  } catch {
    // 没读到别处的最新内容：不知道目标有没有被动过，所以不提交、不提升基线，草稿原样留着。
    errorText.value = t('actionCodename.goal.rereadFailed')
  }
}

// 冲突后读别处的最新目标。读不到就抛出去（不能当成「没变」）；只有「原来就没有目标、现在还是没有」才算空。
async function readLatestGoal(fresh: DossierView): Promise<{ text: string; total: number }> {
  if (!fresh.keyDocs.some((d) => d.path === GOAL_PATH)) {
    if (baseGoal.value === '' && !goalDoc.value) return { text: '', total: 0 }
    throw new Error('goal_missing')
  }
  return readWhole(GOAL_PATH)
}

function onKeydown(ev: KeyboardEvent) {
  if (ev.key === 'Escape' && !saving.value) emit('close')
}
onMounted(() => {
  dialog.value?.showModal()
  dialog.value?.focus({ preventScroll: true })
  window.addEventListener('keydown', onKeydown)
  void load()
})
onBeforeUnmount(() => window.removeEventListener('keydown', onKeydown))
</script>

<template>
  <Teleport to="body">
    <dialog ref="dialog" class="agd" tabindex="-1" aria-labelledby="agd-title" data-testid="action-goal-dialog" @cancel.prevent>
      <header class="agd-head">
        <div class="agd-titles">
          <h2 id="agd-title"><span class="agd-code">{{ action.codename }}</span><small>{{ t('actionCodename.goal.title') }}</small></h2>
          <p class="agd-brief" data-testid="agd-brief">{{ action.brief || t('actionCodename.goal.briefEmpty') }}</p>
        </div>
        <span v-if="goalFinal" class="agd-final" data-testid="agd-final">{{ t('actionCodename.goal.finalized', { date: dateText(goalDoc?.finalizedAt) }) }}</span>
        <button type="button" class="agd-x" :aria-label="t('actionCodename.goal.close')" @click="emit('close')">×</button>
      </header>

      <div class="agd-body">
        <template v-if="editing">
          <label class="agd-f">
            <span>{{ t('actionCodename.goal.briefLabel') }}</span>
            <input v-model="draftBrief" type="text" maxlength="120" data-testid="agd-brief-input" />
          </label>
          <label class="agd-f">
            <span>{{ t('actionCodename.goal.goalLabel') }}</span>
            <textarea v-model="draftGoal" rows="14" spellcheck="false" data-testid="agd-goal-input"></textarea>
          </label>
          <p v-if="confirmFinal" class="agd-confirm" role="alert" data-testid="agd-confirm-final">{{ t('actionCodename.goal.confirmEdit') }}</p>
          <details v-if="latestGoal" class="agd-latest" open data-testid="agd-latest">
            <summary>{{ t('actionCodename.goal.latest') }}</summary>
            <p class="agd-faint">{{ t('actionCodename.goal.keptDraft') }}</p>
            <div class="agd-goal"><MarkdownRenderer :text="latestGoal" /></div>
          </details>
        </template>
        <template v-else>
          <p v-if="loading" class="agd-faint">{{ t('actionCodename.loading') }}</p>
          <p v-else-if="loadFailed" class="agd-faint">{{ t('actionCodename.loadFailed') }} <button type="button" class="agd-link" @click="load">{{ t('actionCodename.retry') }}</button></p>
          <div v-else-if="goal.trim()" class="agd-goal" data-testid="agd-goal"><MarkdownRenderer :text="goal" /></div>
          <p v-else class="agd-faint">{{ t('actionCodename.goal.empty') }}</p>
          <p v-if="goalTooLong && !loading" class="agd-faint" data-testid="agd-too-long">{{ t('actionCodename.goal.tooLong') }}</p>

          <section v-if="steps.trim()" class="agd-sec">
            <h3>{{ t('actionCodename.goal.steps') }}</h3>
            <div class="agd-goal"><MarkdownRenderer :text="steps" /></div>
          </section>
          <section v-if="finalFiles.length" class="agd-sec">
            <h3>{{ t('actionCodename.goal.finalFiles') }}</h3>
            <ul class="agd-files">
              <li v-for="f in finalFiles" :key="f.path"><span>{{ f.path }}</span><small>{{ dateText(f.finalizedAt) }}</small></li>
            </ul>
          </section>
          <section v-if="uniqueLinks.length" class="agd-sec">
            <h3>{{ t('actionCodename.goal.links') }}</h3>
            <div class="agd-links"><EcoJump v-for="l in uniqueLinks" :key="l.key" :name="l.productName" :href="l.href" /></div>
          </section>
        </template>
        <p v-if="errorText" class="agd-err" role="alert" data-testid="agd-error">{{ errorText }}</p>
      </div>

      <footer class="agd-foot">
        <template v-if="editing">
          <button type="button" class="agd-btn" :disabled="saving" @click="editing = false; confirmFinal = false">{{ t('actionCodename.cancel') }}</button>
          <button type="button" class="agd-btn primary" :disabled="saving || (!changedBrief && !changedGoal)" data-testid="agd-save" @click="save(confirmFinal)">
            {{ saving ? t('actionCodename.goal.saving') : confirmFinal ? t('actionCodename.goal.confirmEditYes') : t('actionCodename.goal.save') }}
          </button>
        </template>
        <template v-else>
          <button v-if="action.state !== 'ended'" type="button" class="agd-btn" data-testid="agd-edit" :disabled="loading || loadFailed || goalTooLong" @click="startEdit">{{ t('actionCodename.goal.edit') }}</button>
          <button type="button" class="agd-btn primary" @click="emit('close')">{{ t('actionCodename.goal.close') }}</button>
        </template>
      </footer>
    </dialog>
  </Teleport>
</template>

<style scoped>
.agd {
  margin: auto; box-sizing: border-box; width: min(680px, calc(100vw - 24px)); height: min(640px, calc(100dvh - 48px));
  padding: 0; border: 1px solid var(--line); border-radius: 14px; background: var(--paper); color: var(--ink);
  display: flex; flex-direction: column; overflow: hidden; animation: agd-pop .26s cubic-bezier(.22, 1, .36, 1) both;
}
.agd:not([open]) { display: none; }
.agd:focus { outline: none; }
.agd::backdrop { background: rgba(8, 12, 20, .5); animation: agd-fade .2s ease both; }
.agd-head { flex: none; display: flex; align-items: flex-start; gap: 12px; padding: 18px 20px 12px 22px; border-bottom: 1px solid var(--line-2); }
.agd-titles { flex: 1 1 auto; min-width: 0; }
.agd-head h2 { display: flex; align-items: baseline; gap: 10px; margin: 0; font-size: 20px; font-weight: 700; letter-spacing: .01em; }
.agd-head h2 small { color: var(--ink-faint); font-size: 12px; font-weight: 500; }
.agd-brief { margin: 6px 0 0; color: var(--ink-2); font-size: 13px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.agd-final { flex: none; align-self: center; padding: 2px 9px; border-radius: 999px; background: var(--teal-wash); color: var(--teal-ink); font-size: 11.5px; white-space: nowrap; }
.agd-x { flex: none; width: 28px; height: 28px; border: 0; border-radius: 8px; background: none; color: var(--ink-faint); font-size: 20px; line-height: 1; cursor: pointer; transition: background .15s, color .15s; }
.agd-x:hover { background: var(--paper-3); color: var(--ink); }
.agd-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 16px 22px; }
.agd-goal { font-size: 13.5px; line-height: 1.75; }
.agd-sec { margin-top: 20px; }
.agd-sec h3 { margin: 0 0 8px; color: var(--ink-faint); font-size: 11px; font-weight: 600; letter-spacing: .1em; }
.agd-files { margin: 0; padding: 0; list-style: none; display: grid; gap: 4px; font-size: 13px; }
.agd-files li { display: flex; justify-content: space-between; gap: 12px; padding: 5px 0; border-top: 1px dashed var(--line-2); }
.agd-files li:first-child { border-top: 0; }
.agd-files small { color: var(--ink-faint); }
.agd-links { display: flex; flex-wrap: wrap; gap: 8px; }
.agd-faint { color: var(--ink-faint); font-size: 13px; }
.agd-link { border: 0; background: none; color: var(--azure); font: inherit; cursor: pointer; }
.agd-f { display: flex; flex-direction: column; gap: 5px; margin-bottom: 12px; font-size: 12px; color: var(--ink-2); }
.agd-f input, .agd-f textarea { box-sizing: border-box; width: 100%; padding: 8px 10px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2); color: var(--ink); font: inherit; font-size: 13px; }
.agd-f textarea { resize: vertical; line-height: 1.65; min-height: 220px; }
.agd-latest { margin: 8px 0 12px; padding: 8px 12px; border: 1px dashed var(--line); border-radius: 8px; font-size: 13px; }
.agd-latest summary { cursor: pointer; color: var(--ink-2); font-weight: 600; }
.agd-confirm { padding: 8px 12px; border-radius: 8px; background: var(--gold-wash); color: var(--gold-ink); font-size: 12.5px; }
.agd-err { margin: 10px 0 0; color: var(--verm-ink); font-size: 12.5px; }
.agd-foot { flex: none; display: flex; justify-content: flex-end; gap: 8px; padding: 12px 22px 16px; border-top: 1px solid var(--line-2); }
.agd-btn { font: inherit; font-size: 13px; padding: 8px 14px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2); color: var(--ink); cursor: pointer; transition: border-color .18s, transform .18s; }
.agd-btn:hover:not(:disabled) { border-color: var(--azure); color: var(--azure); }
.agd-btn:active:not(:disabled) { transform: scale(.97); }
.agd-btn:disabled { opacity: .55; cursor: default; }
.agd-btn.primary { background: var(--azure); border-color: var(--azure); color: var(--on-accent); font-weight: 600; }
.agd-btn.primary:hover:not(:disabled) { background: var(--azure-strong); color: var(--on-accent); }
@keyframes agd-pop { from { opacity: 0; transform: translateY(8px) scale(.98); } to { opacity: 1; transform: none; } }
@keyframes agd-fade { from { opacity: 0; } to { opacity: 1; } }
@media (prefers-reduced-motion: reduce) { .agd, .agd::backdrop { animation: none; } }
</style>
