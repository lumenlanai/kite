<script setup lang="ts">
// 「调用上限」弹框（只给部署管理员）：四项上限，留空或 0 = 不限；每行带推荐值胶囊与「用推荐值」（只填进输入框，不保存）。
// 推荐值是按这台服务器的 CPU / 内存估的，只供参考，点保存才生效。
// 弹框高度固定：顶部说明行、每行说明位、底部「上次修改」行都始终占位；错误与提示走说明位或顶部浮层，任何一行的位置与高度不因它们出现而变。
import { computed, onMounted, reactive, ref } from 'vue'
import { t } from '../../i18n'
import { toast, toastError } from '../../composables/useToast'
import { McpApiError, mcpApi, mcpErrorText } from '../../api/mcpServicesApi'
import type { MCPLimitsView, MCPLimitValues } from '../../api/mcpServices'
import { timeText } from './mcpLabels'
import PhraseText from '../PhraseText.vue'
import { useAuthStore } from '../../stores/auth'
import { agoText } from '../../util/agoText'

const emit = defineEmits<{ close: []; saved: [] }>()

const KEYS = ['maxUserServices', 'bindingCallsPerMin', 'userCallsPerMin', 'userCallsPerDay'] as const
type Key = (typeof KEYS)[number]
const HINT: Partial<Record<Key, 'mcp.limits.h.maxUserServices' | 'mcp.limits.h.userCallsPerMin' | 'mcp.limits.h.userCallsPerDay'>> = {
  maxUserServices: 'mcp.limits.h.maxUserServices',
  userCallsPerMin: 'mcp.limits.h.userCallsPerMin',
  userCallsPerDay: 'mcp.limits.h.userCallsPerDay',
}

const view = ref<MCPLimitsView | null>(null)
const busy = ref(false)
const form = reactive<Record<Key, string>>({ maxUserServices: '', bindingCallsPerMin: '', userCallsPerMin: '', userCallsPerDay: '' })
const err = reactive<Record<Key, string>>({ maxUserServices: '', bindingCallsPerMin: '', userCallsPerMin: '', userCallsPerDay: '' })
const firstInput = ref<HTMLInputElement[] | null>(null)

/** 毫核 → 「0.5」「2.5」「4」。 */
const cores = computed(() => (view.value ? String(Number((view.value.basis.milliCores / 1000).toFixed(2))) : ''))
const memory = computed(() => {
  const m = view.value?.basis.memoryMiB
  if (!m) return ''
  return m >= 1024 ? `${Number((m / 1024).toFixed(1))} GB` : `${m} MB`
})
const basisText = computed(() => {
  if (!view.value) return ''
  return memory.value ? t('mcp.limits.basis', { cores: cores.value, mem: memory.value }) : t('mcp.limits.basisNoMem', { cores: cores.value })
})
// updatedBy 是账号标识，不直接显示：本人写「你」，别人只写时间。
const auth = useAuthStore()
const byText = computed(() => {
  const v = view.value
  if (!v?.updatedAt) return ''
  const time = agoText(new Date(v.updatedAt).toISOString())
  return v.updatedBy && v.updatedBy === auth.user?.id ? t('mcp.limits.byYou', { time }) : t('mcp.limits.byAt', { time })
})
// 名称按短语断行：只在 breakBefore 列出的短语起点前给断点，不从词中间断。
function nameParts(k: Key): string[] {
  const name = t(`mcp.limits.f.${k}` as 'mcp.limits.f.maxUserServices')
  const at = t('mcp.limits.breakBefore')
  return at ? name.split(new RegExp(`(?=${at})`)).filter(Boolean) : [name]
}
const suggested = (k: Key) => view.value?.recommended[k] ?? 0

function fill(v: MCPLimitsView) {
  view.value = v
  for (const k of KEYS) {
    form[k] = v.values[k] === 0 ? '' : String(v.values[k])
    err[k] = ''
  }
}
function clearErr() {
  for (const k of KEYS) err[k] = ''
}
function rangeText(k: Key) {
  const r = view.value!.ranges[k]
  return t('mcp.limits.err.range', { min: r.min, max: r.max })
}

onMounted(async () => {
  try {
    fill(await mcpApi.getLimits())
    firstInput.value?.[0]?.focus()
  } catch (e) {
    toastError(mcpErrorText(e))
    emit('close')
  }
})

/** 留空 = 0；其余必须是范围内的整数。 */
function parse(k: Key): number | null {
  const raw = form[k].trim()
  if (raw === '') return 0
  if (!/^\d+$/.test(raw)) return null
  const n = Number(raw)
  const r = view.value!.ranges[k]
  return n === 0 || (n >= r.min && n <= r.max) ? n : null
}

async function save() {
  const v = view.value
  if (busy.value || !v) return
  clearErr()
  const values = {} as MCPLimitValues
  let bad = false
  for (const k of KEYS) {
    const n = parse(k)
    if (n === null) {
      err[k] = rangeText(k)
      bad = true
    } else values[k] = n
  }
  if (bad) return
  busy.value = true
  try {
    await mcpApi.putLimits(v.version, values)
    toast(t('mcp.limits.saved'))
    emit('saved')
  } catch (e) {
    const code = e instanceof McpApiError ? e.code : ''
    const field = e instanceof McpApiError ? e.field : ''
    if (code === 'mcp_limits_stale') {
      // 别处刚改过：换成最新值，让本人看过再保存。
      try {
        fill(await mcpApi.getLimits())
        toast(t('mcp.limits.stale'))
      } catch (e2) {
        toastError(mcpErrorText(e2))
      }
    } else if (code === 'mcp_input_invalid' && (KEYS as readonly string[]).includes(field)) err[field as Key] = rangeText(field as Key)
    else toastError(mcpErrorText(e))
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="mld-mask" data-testid="mcp-limits-mask" @click.self="emit('close')" @keydown.esc="emit('close')">
    <form class="mld" role="dialog" aria-modal="true" aria-labelledby="mld-title" :aria-busy="busy || !view" data-testid="mcp-limits-dialog" @submit.prevent="save">
      <header class="mld-head">
        <h2 id="mld-title">{{ t('mcp.limits.title') }}</h2>
        <button type="button" class="mld-x" :aria-label="t('mcp.dlg.close')" :disabled="busy" data-testid="mcp-limits-close" @click="emit('close')">✕</button>
      </header>

      <p class="mld-basis" data-testid="mcp-limits-basis"><PhraseText :text="basisText" /></p>

      <div class="mld-body">
        <div v-for="k in KEYS" :key="k" class="mld-row" :data-testid="`mcp-limits-row-${k}`">
          <label class="mld-name" :for="`mld-${k}`"><template v-for="(part, i) in nameParts(k)" :key="i"><wbr v-if="i" />{{ part }}</template></label>
          <input :id="`mld-${k}`" ref="firstInput" v-model="form[k]" class="mld-input" type="text" inputmode="numeric" autocomplete="off" :placeholder="t('mcp.limits.noLimit')" :readonly="busy" :disabled="!view" :aria-invalid="!!err[k] || undefined" :aria-describedby="`mld-note-${k}`" :data-testid="`mcp-limits-input-${k}`" @input="err[k] = ''" />
          <span v-if="view" class="mld-chip" :data-testid="`mcp-limits-chip-${k}`">{{ t('mcp.limits.suggested', { n: suggested(k) }) }}</span>
          <button v-if="view" type="button" class="mld-use" :disabled="busy" :data-testid="`mcp-limits-use-${k}`" @click="form[k] = String(suggested(k)); err[k] = ''">{{ t('mcp.limits.use') }}</button>
          <span :id="`mld-note-${k}`" class="mld-note" :data-err="!!err[k] || undefined" :role="err[k] ? 'alert' : undefined" :data-testid="`mcp-limits-note-${k}`">{{ err[k] || (HINT[k] ? t(HINT[k]!) : '') }}</span>
        </div>
      </div>

      <p class="mld-foot"><PhraseText :text="t('mcp.limits.note')" /></p>
      <p class="mld-by" data-testid="mcp-limits-by" :title="view?.updatedAt ? timeText(view.updatedAt) : undefined">{{ byText }}</p>

      <div class="mld-acts">
        <button type="button" class="mld-btn" :disabled="busy" data-testid="mcp-limits-cancel" @click="emit('close')">{{ t('common.cancel') }}</button>
        <button type="submit" class="mld-btn primary" :disabled="busy || !view" data-testid="mcp-limits-save">{{ t('mcp.dlg.save') }}</button>
      </div>
    </form>
  </div>
</template>

<style scoped>
.mld-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
/* 高度固定：说明行、说明位、「上次修改」行都预留，提示出现与消失时弹框里的每一行都不动。 */
.mld { display: flex; flex-direction: column; box-sizing: border-box; width: min(560px, 100%); height: min(560px, calc(100dvh - 40px)); padding: 22px 24px 20px; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 16px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.mld-head { flex: none; display: flex; align-items: center; gap: 10px; }
.mld-head h2 { flex: 1; min-width: 0; margin: 0; font-size: 18px; font-weight: 600; line-height: 1.35; }
.mld-x { flex: none; width: 28px; height: 28px; font: inherit; font-size: 14px; color: var(--ink-2); background: transparent; border: 0; border-radius: 8px; cursor: pointer; }
.mld-x:hover:not(:disabled) { background: var(--paper-3); }
.mld-basis { flex: none; min-height: 40px; margin: 8px 0 0; font-size: 12.5px; line-height: 20px; color: var(--ink-2); text-wrap: pretty; line-break: strict; overflow-wrap: anywhere; }
.mld-body { flex: 1 1 auto; min-height: 0; margin-top: 6px; overflow-y: auto; overscroll-behavior: contain; }
.mld-row { display: grid; grid-template-columns: minmax(0, 1fr) 120px 118px 108px; align-items: center; gap: 2px 10px; padding: 8px 0 0; }
.mld-name { font-size: 13px; font-weight: 600; line-height: 1.5; color: var(--ink); word-break: keep-all; overflow-wrap: break-word; text-wrap: pretty; line-break: strict; }
.mld-input { display: block; width: 100%; box-sizing: border-box; padding: 8px 10px; font: inherit; font-size: 14px; text-align: right; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; }
.mld-input::placeholder { color: var(--ink-faint); }
.mld-input:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.mld-input[aria-invalid='true'] { border-color: var(--vermilion); }
.mld-chip { padding: 2px 10px; text-align: center; font-size: 12px; white-space: nowrap; color: var(--ink-2); background: var(--paper-3); border-radius: 999px; }
.mld-use { padding: 4px 2px; font: inherit; font-size: 12.5px; color: var(--azure-strong); background: none; border: 0; cursor: pointer; white-space: nowrap; }
.mld-use:disabled { opacity: .55; cursor: default; }
/* 说明位：始终占一行高，有没有错误布局都不变；错误替换说明。 */
.mld-note { grid-column: 1 / -1; min-height: 18px; font-size: 12px; line-height: 18px; color: var(--ink-faint); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.mld-note[data-err] { color: var(--vermilion); }
.mld-foot { flex: none; min-height: 36px; margin: 8px 0 0; font-size: 12px; line-height: 18px; color: var(--ink-faint); text-wrap: pretty; line-break: strict; overflow-wrap: anywhere; }
.mld-by { flex: none; min-height: 18px; margin: 2px 0 0; font-size: 12px; line-height: 18px; color: var(--ink-faint); overflow-wrap: anywhere; }
.mld-acts { flex: none; display: flex; justify-content: flex-end; gap: 10px; margin-top: 14px; }
.mld-btn { min-width: 76px; padding: 9px 16px; font: inherit; font-size: 13px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.mld-btn:disabled { opacity: .6; cursor: default; }
.mld-btn.primary { color: var(--on-accent); background: var(--azure); border-color: var(--azure); }
.mld :focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.mld .mld-input:focus-visible { outline: none; }
@media (max-width: 640px) {
  .mld-mask { align-items: flex-end; padding: 0; }
  .mld { width: 100vw; height: min(720px, 94dvh); border-radius: 16px 16px 0 0; padding: 18px 16px calc(16px + env(safe-area-inset-bottom, 0px)); }
  /* 窄屏每行拆两行：上为名称，下为输入框 + 推荐胶囊 + 用推荐值；列宽固定，各行对齐。 */
  .mld-row { grid-template-columns: minmax(0, 1fr) 88px 72px; }
  .mld-name { grid-column: 1 / -1; }
  .mld-note { min-height: 18px; }
}
</style>
