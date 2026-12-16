<script setup lang="ts">
// 插件详情（插件包与自建 · 服务）：设置 · 插件页签的右栏，不开浮层页。
// 标题行：名字 + 状态胶囊 + 一个主操作 + 「更多」。主操作按状态定（更新 / 启用 / 卸载 / 登录 / 重新读取），其余收进「更多」，删除类在最底、红字。
// 需要你处理的那件事写在摘要下面那一行（这条插件自身内容的固定位置），不在卡片外加提示条。
import { computed, ref } from 'vue'
import { lt, RISK_KEY } from '../../util/opsFormat'
import type { OpsPolicy } from '../../wire/events'
import type { PluginView } from '../../api/plugins'
import OpsTierPicker from '../ops/OpsTierPicker.vue'
import PopupMenu, { type PopupMenuItem } from '../PopupMenu.vue'
import PluginCards from './PluginCards.vue'
import PluginPaneHead from './PluginPaneHead.vue'
import { audienceText, authText, pluginStatus, pt, runOnText, sourceText } from './pluginText'
import { t, type MessageKey } from '../../i18n'

const props = defineProps<{ plugin: PluginView }>()
export type PluginAct = 'upgrade' | 'enable' | 'disable' | 'uninstall' | 'signin' | 'refresh' | 'edit' | 'checkUpdate' | 'records' | 'changeRunOn'
const emit = defineEmits<{ act: [act: PluginAct]; policy: [policy: OpsPolicy]; card: [label: string] }>()

const p = computed(() => props.plugin)
const status = computed(() => pluginStatus(p.value))
const custom = computed(() => p.value.kind === 'custom_tools')
const isOff = computed(() => p.value.state === 'disabled')

const primary = computed<{ act: PluginAct; label: string; danger?: boolean } | null>(() => {
  const x = p.value
  if (x.state === 'revoked') return { act: 'uninstall', label: pt('plugins.act.uninstall') }
  if (isOff.value) return { act: 'enable', label: pt('plugins.act.enable') }
  if (custom.value && x.unreachable) return { act: 'refresh', label: pt('plugins.act.refresh') }
  if (x.credentialState === 'needs_binding' || x.credentialState === 'expired') return { act: 'signin', label: pt('plugins.act.signin') }
  if (x.availableVersion) return { act: 'upgrade', label: pt('plugins.act.upgradeTo', { v: x.availableVersion }) }
  return null
})

const moreOpen = ref(false)
const moreBtn = ref<HTMLElement | null>(null)
const moreItems = computed<PopupMenuItem[]>(() => {
  const go = (act: PluginAct) => () => { moreOpen.value = false; emit('act', act) }
  const items: PopupMenuItem[] = []
  if (custom.value) {
    if (primary.value?.act !== 'refresh') items.push({ label: pt('plugins.act.refresh'), onClick: go('refresh'), testid: 'plugin-refresh' })
    items.push({ label: pt('plugins.act.edit'), onClick: go('edit'), testid: 'plugin-edit' })
  } else {
    if (p.value.state !== 'revoked' && !p.value.availableVersion) items.push({ label: pt('plugins.act.checkUpdate'), onClick: go('checkUpdate') })
  }
  items.push({ label: pt('plugins.act.records'), onClick: go('records') })
  if (p.value.state !== 'revoked' && primary.value?.act !== 'enable') {
    items.push(isOff.value ? { label: pt('plugins.act.enable'), onClick: go('enable') } : { label: pt('plugins.act.disable'), onClick: go('disable'), testid: 'plugin-disable', separatorBefore: true })
  }
  if (primary.value?.act !== 'uninstall') {
    items.push({ label: pt(custom.value ? 'plugins.act.remove' : 'plugins.act.uninstall'), danger: true, onClick: go('uninstall'), testid: 'plugin-uninstall', separatorBefore: !items.some((i) => i.separatorBefore) })
  }
  return items
})

const riskText = (r: string) => t((RISK_KEY as Record<string, MessageKey>)[r] ?? RISK_KEY.unrated)
const policy = computed({ get: () => p.value.policy!, set: (v: OpsPolicy) => emit('policy', v) })

/** 摘要一行：来源 · 版本 · 运行在（或服务地址）· 给谁用。 */
const summary = computed(() => {
  const x = p.value
  const parts = [sourceText(x)]
  if (x.version) parts.push(pt('plugins.version', { v: x.version }))
  if (x.kind === 'package' && x.publisher && x.source === 'third_party') parts.push(pt('plugins.from', { who: x.publisher }))
  parts.push(runOnText(x))
  if (custom.value) parts.push(audienceText(x))
  return parts.filter(Boolean)
})
/** 摘要下的说明行：第三方的提醒、或需要你处理的事。没有就不占这一行。 */
const note = computed<{ text: string; tone: string } | null>(() => {
  const s = status.value
  if (s.need && s.cls !== 'az' && s.dot !== '') return { text: s.need, tone: s.cls }
  if (s.need && p.value.availableVersion) return { text: s.need, tone: 'az' }
  if (p.value.source === 'third_party') return { text: pt('plugins.note.thirdParty'), tone: 'warn' }
  return null
})
</script>

<template>
  <PluginPaneHead :title="lt(p.name)" :tag="{ text: status.text, cls: status.cls }">
    <button v-if="primary" type="button" class="wb-btn primary" data-testid="plugin-primary" @click="emit('act', primary.act)">{{ primary.label }}</button>
    <button ref="moreBtn" type="button" class="wb-btn" aria-haspopup="menu" :aria-expanded="moreOpen" data-testid="plugin-more" @click="moreOpen = !moreOpen">
      {{ pt('plugins.act.more') }}<span class="wb-ico" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></span>
    </button>
    <PopupMenu :open="moreOpen" :anchor="moreBtn" :items="moreItems" :label="pt('plugins.act.more')" testid="plugin-more-menu" @close="moreOpen = false" />
  </PluginPaneHead>

  <div class="pd-body" data-testid="plugin-detail" :data-kind="p.kind">
    <div class="pd-sum">
      <p class="pd-line"><span v-for="(s, i) in summary" :key="i">{{ s }}</span></p>
      <p v-if="note" class="pd-note" :data-tone="note.tone" data-testid="plugin-note">{{ note.text }}</p>
      <p v-else-if="lt(p.description)" class="pd-desc">{{ lt(p.description) }}</p>
    </div>

    <section v-if="p.cards?.length">
      <p class="wb-sec">{{ pt('plugins.sec.overview') }}</p>
      <PluginCards :cards="p.cards" @action="(l) => emit('card', l)" />
    </section>

    <section>
      <p class="wb-sec">{{ pt('plugins.sec.abilities') }}<small v-if="p.tools.length" class="pd-cnt">{{ pt('plugins.abilities.count', { n: p.tools.length }) }}</small></p>
      <!-- 插件包：按风险档位设定（与运维连接同一套）；自建服务：逐项列出，沿用它现有的设置，不在这里改档位 -->
      <OpsTierPicker v-if="!custom && p.tools.length && p.policy" v-model="policy" :tools="p.tools" :readonly="p.state === 'revoked'" />
      <ul v-else-if="p.tools.length" class="wb-card pd-tools" data-testid="plugin-tool-list">
        <li v-for="x in p.tools" :key="x.name" class="pd-tool"><span>{{ lt(x.label) }}</span><span class="risk-pill" :data-r="x.risk">{{ riskText(x.risk) }}</span></li>
      </ul>
      <div v-else class="pd-none" data-testid="plugin-no-tools">
        <span>{{ pt(p.unreachable ? 'plugins.abilities.unreachable' : 'plugins.abilities.none') }}</span>
        <button v-if="p.unreachable" type="button" class="pd-link" @click="emit('act', 'refresh')">{{ pt('plugins.act.refresh') }}</button>
      </div>
    </section>

    <section>
      <p class="wb-sec">{{ pt(custom ? 'plugins.sec.connection' : 'plugins.sec.runAndConnect') }}</p>
      <div class="wb-card pd-rows" data-testid="plugin-rows">
        <template v-if="custom">
          <div class="wb-row pd-row"><span class="k">{{ pt('plugins.row.endpoint') }}</span><span class="v"><code class="pd-host">{{ p.custom?.endpointHost }}</code></span><span></span></div>
          <div class="wb-row pd-row"><span class="k">{{ pt('plugins.row.auth') }}</span><span class="v">{{ authText(p.custom?.authKind) }}<small v-if="p.credentialState === 'needs_binding'">{{ pt('plugins.row.authNotYet') }}</small><small v-else-if="p.credentialState === 'ready' && p.custom?.authKind !== 'none'">{{ pt('plugins.row.authDone') }}</small></span><button v-if="p.credentialState === 'needs_binding' || p.credentialState === 'expired'" type="button" class="pd-link" @click="emit('act', 'signin')">{{ pt('plugins.act.signin') }}</button><button v-else-if="p.custom?.authKind === 'token'" type="button" class="pd-link" @click="emit('act', 'edit')">{{ pt('plugins.row.replace') }}</button><span v-else></span></div>
          <div class="wb-row pd-row"><span class="k">{{ pt('plugins.row.egress') }}</span><span class="v">{{ runOnText(p) }}<small>{{ pt('plugins.row.egressHint') }}</small></span><button type="button" class="pd-link" @click="emit('act', 'edit')">{{ pt('plugins.row.change') }}</button></div>
          <div class="wb-row pd-row"><span class="k">{{ pt('plugins.row.audience') }}</span><span class="v">{{ audienceText(p) }}<small v-if="p.custom?.audience.members">{{ pt('plugins.row.members', { n: p.custom.audience.members }) }}</small></span><span></span></div>
        </template>
        <template v-else>
          <div class="wb-row pd-row"><span class="k">{{ pt('plugins.row.runOn') }}</span><span class="v">{{ runOnText(p) }}<small v-if="p.runOn.kind === 'machine'">{{ pt('plugins.row.runOnMachineHint') }}</small></span><button v-if="p.source !== 'third_party' && p.state !== 'revoked'" type="button" class="pd-link" @click="emit('act', 'changeRunOn')">{{ pt('plugins.row.change') }}</button><span v-else></span></div>
          <div v-if="p.credentialName" class="wb-row pd-row"><span class="k">{{ pt('plugins.row.credential') }}</span><span class="v">{{ lt(p.credentialName) }}<small>{{ pt('plugins.row.credentialFrom') }}</small></span><span></span></div>
          <div class="wb-row pd-row"><span class="k">{{ pt('plugins.row.hosts') }}</span><span class="v pd-hosts"><code v-for="h in p.hosts" :key="h" class="pd-host">{{ h }}</code></span><span></span></div>
        </template>
      </div>
    </section>

    <section>
      <p class="wb-sec">{{ pt('plugins.sec.recent') }}</p>
      <div class="wb-card pd-rows">
        <div class="wb-row pd-row"><span class="k">{{ pt('plugins.recent.label') }}</span><span class="v">{{ p.recent ? lt(p.recent) : pt('plugins.recent.none') }}</span><button type="button" class="pd-link" @click="emit('act', 'records')">{{ pt('plugins.act.records') }}</button></div>
      </div>
    </section>
  </div>
</template>

<style scoped>
.pd-body { display: flex; flex-direction: column; gap: 4px; padding: 14px 18px 20px; }
.pd-body section .wb-sec:first-child { margin-top: 18px; }
.pd-sum { display: flex; flex-direction: column; gap: 6px; }
.pd-line { display: flex; flex-wrap: wrap; gap: 4px 16px; margin: 0; color: var(--ink-2); font-size: 12.5px; }
.pd-desc { margin: 0; font-size: 13px; color: var(--ink); }
.pd-note { margin: 0; font-size: 13px; line-height: 1.6; color: var(--ink-2); }
.pd-note[data-tone='warn'] { color: var(--gold-ink); }
.pd-note[data-tone='bad'] { color: var(--verm-ink); }
.pd-note[data-tone='az'] { color: var(--azure-ink); }
.pd-cnt { margin-left: 8px; font-weight: 400; color: var(--ink-faint); font-size: 12px; }
.pd-none { display: flex; align-items: center; gap: 10px; min-height: 48px; padding: 6px 12px; border: 1px dashed var(--line); border-radius: 10px; color: var(--ink-2); font-size: 13px; }
.pd-rows { background: var(--paper); }
.pd-tools { margin: 0; padding: 0; list-style: none; background: var(--paper); }
.pd-tool { display: flex; align-items: center; justify-content: space-between; gap: 12px; min-height: 40px; padding: 6px 14px; border-top: 1px solid var(--line-2); font-size: 13px; color: var(--ink); }
.pd-tool:first-child { border-top: 0; }
.pd-row { grid-template-columns: 96px minmax(0, 1fr) auto; min-height: 48px; padding-top: 9px; padding-bottom: 9px; }
.pd-row:hover { background: transparent; }
.pd-row .k { color: var(--ink-2); font-size: 12.5px; }
.pd-row .v { display: flex; flex-direction: column; align-items: flex-start; gap: 2px; min-width: 0; }
.pd-row .v small { color: var(--ink-faint); font-size: 12px; }
.pd-hosts { flex-direction: row !important; flex-wrap: wrap; gap: 6px !important; }
.pd-host { display: inline-block; max-width: 100%; padding: 1px 8px; border-radius: 6px; background: var(--paper-3); font-size: 12px; overflow-wrap: anywhere; }
.pd-link { border: 0; background: none; padding: 2px 4px; color: var(--azure-ink); font: inherit; font-size: 12.5px; cursor: pointer; white-space: nowrap; border-radius: 6px; }
.pd-link:hover { background: var(--azure-wash); }
@media (max-width: 680px) { .pd-row { grid-template-columns: 1fr auto; } .pd-row .k { grid-column: 1 / -1; } }
</style>
