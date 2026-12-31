<script setup lang="ts">
// 连接教程：内容全部来自插件清单，这里只认「文字、链接、代码」三种，一律当纯文本显示，不认是哪一家。
import { computed, ref } from 'vue'
import SettingsDialogShell from '../settings/SettingsDialogShell.vue'
import PhraseText from '../PhraseText.vue'
import { toastError, toastSuccess } from '../../composables/useToast'
import { t } from '../../i18n'
import { lt } from '../../util/opsFormat'
import type { ConnectGuide } from '../../wire/plugins'

const props = defineProps<{ title: string; guide: ConnectGuide; /** 不是官方插件：写明教程是谁写的，复制前提醒先看一遍。 */ thirdParty?: boolean }>()
const emit = defineEmits<{ close: [] }>()
const at = ref(0)
const steps = computed(() => props.guide.ways[at.value]?.steps ?? [])
// 长代码先收起，免得后面的步骤被推到看不见；第三方的要人先看一遍，所以直接展开。
const LONG = 8
const open = ref(new Set<string>())
const long = (code: string) => code.split('\n').length > LONG
const shown = (i: number) => !!props.thirdParty || open.value.has(`${at.value}-${i}`)
const toggle = (i: number) => { const k = `${at.value}-${i}`; const s = new Set(open.value); if (!s.delete(k)) s.add(k); open.value = s }
async function copy(text: string) {
  try { await navigator.clipboard.writeText(text); toastSuccess(t('plugins.connect.copied')) } catch { toastError(t('plugins.toast.failed')) }
}
const safe = (url: string) => (/^https:\/\//i.test(url) ? url : undefined)
</script>

<template>
  <SettingsDialogShell :title="title" wide testid="connect-guide" @close="emit('close')">
    <p v-if="thirdParty" class="rds-note" data-testid="guide-author">{{ t('vault.guide.author') }}</p>
    <div v-if="guide.ways.length > 1" class="gd-seg" role="radiogroup" :aria-label="t('vault.guide.how')">
      <label v-for="(w, i) in guide.ways" :key="i" :class="{ on: at === i }"><input v-model="at" type="radio" name="guide-way" :value="i" :data-testid="`guide-way-${i}`" />{{ lt(w.title) }}</label>
    </div>
    <ol class="gd-steps" data-testid="guide-steps">
      <li v-for="(s, i) in steps" :key="`${at}-${i}`">
        <p><PhraseText :text="lt(s.text)" /></p>
        <a v-if="s.link && safe(s.link.url)" class="wb-btn gd-link" :href="safe(s.link.url)" target="_blank" rel="noopener noreferrer">{{ lt(s.link.label) }}<span class="wb-ico" style="--src: url(/icons/wb/external.svg)" aria-hidden="true"></span></a>
        <div v-if="s.code" class="gd-code">
          <div class="gd-bar">
            <span>{{ thirdParty ? t('vault.guide.readFirst') : '' }}</span>
            <button v-if="long(lt(s.code)) && !thirdParty" type="button" :aria-expanded="shown(i)" data-testid="guide-toggle" @click="toggle(i)">{{ t(shown(i) ? 'vault.guide.less' : 'vault.guide.more') }}</button>
            <button type="button" data-testid="guide-copy" @click="copy(lt(s.code))">{{ t('plugins.connect.copy') }}</button>
          </div>
          <pre :data-cut="long(lt(s.code)) && !shown(i)"><code>{{ lt(s.code) }}</code></pre>
        </div>
      </li>
    </ol>
    <template #foot><button type="button" class="wb-btn primary" data-testid="guide-done" @click="emit('close')">{{ t('vault.guide.done') }}</button></template>
  </SettingsDialogShell>
</template>

<style scoped>
.gd-seg { display: inline-flex; justify-self: start; max-width: 100%; padding: 3px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper-3); }
.gd-seg label { position: relative; padding: 5px 14px; border-radius: 7px; font-size: 12.5px; color: var(--ink-2); cursor: pointer; }
.gd-seg label.on { background: var(--paper); color: var(--ink); font-weight: 600; box-shadow: 0 1px 2px rgba(0, 0, 0, .12); }
.gd-seg input { position: absolute; inset: 0; margin: 0; opacity: 0; cursor: pointer; }
.gd-seg label:focus-within { outline: 2px solid var(--azure); outline-offset: 1px; }
.gd-steps { display: grid; gap: 16px; min-width: 0; margin: 2px 0 4px; padding: 0; list-style: none; counter-reset: gd; }
.gd-steps li { position: relative; min-width: 0; padding-left: 32px; counter-increment: gd; }
.gd-steps li::before { content: counter(gd); position: absolute; left: 0; top: 0; width: 22px; height: 22px; border-radius: 50%; background: var(--azure-wash); color: var(--azure-ink); font-size: 12px; font-weight: 600; line-height: 22px; text-align: center; }
.gd-steps p { margin: 0; font-size: 13.5px; line-height: 22px; color: var(--ink); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.gd-link { display: inline-flex; align-items: center; gap: 6px; margin-top: 8px; text-decoration: none; }
.gd-link .wb-ico { width: 12px; height: 12px; }
.gd-code { margin-top: 8px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper-2); overflow: hidden; }
.gd-bar { display: flex; align-items: center; gap: 14px; min-height: 34px; padding: 0 12px; border-bottom: 1px solid var(--line-2); font-size: 12.5px; color: var(--gold-ink); }
.gd-bar span { flex: 1 1 auto; min-width: 0; }
.gd-bar button { flex: none; padding: 4px 0; border: 0; background: none; color: var(--azure-ink); font: inherit; cursor: pointer; }
.gd-bar button:hover { text-decoration: underline; }
.gd-bar button:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; border-radius: 4px; }
.gd-code pre { margin: 0; padding: 10px 12px; font-family: var(--mono, ui-monospace, monospace); font-size: 12px; line-height: 1.65; color: var(--ink); white-space: pre-wrap; overflow-wrap: anywhere; }
/* 收起时露出开头几行，下沿淡出，看得出后面还有。 */
.gd-code pre[data-cut='true'] { max-height: 9.9em; overflow: hidden; -webkit-mask-image: linear-gradient(#000 60%, transparent); mask-image: linear-gradient(#000 60%, transparent); }
</style>
