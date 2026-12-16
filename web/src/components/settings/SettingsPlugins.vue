<script setup lang="ts">
// 设置 · 插件页签：入口位置的对照外壳（D-PLUG v4 §6.0 U6）。推荐方案是顶栏「插件」整页（views/PluginsView.vue），
// 用户定了入口后删掉没选中的那个外壳。状态、操作与深链都在 ../plugins/usePluginsHub.ts，两个外壳共用同一份。
// 设置本身已经是一层弹框，所以添加、确认、表单都在右栏换视图，不叠弹框；主操作进设置弹框底栏。
import { computed } from 'vue'
import { lt } from '../../util/opsFormat'
import type { PluginView } from '../../api/plugins'
import { useSettingsUiStore } from '../../stores/settingsUi'
import PluginAddFlow from '../plugins/PluginAddFlow.vue'
import PluginConfirmPane from '../plugins/PluginConfirmPane.vue'
import PluginDetail from '../plugins/PluginDetail.vue'
import PluginGuideDetail from '../plugins/PluginGuideDetail.vue'
import PluginGuideForm from '../plugins/PluginGuideForm.vue'
import PluginServiceForm from '../plugins/PluginServiceForm.vue'
import PluginSignIn from '../plugins/PluginSignIn.vue'
import { pluginStatus, pt, railMeta } from '../plugins/pluginText'
import { usePluginsHub } from '../plugins/usePluginsHub'

const emit = defineEmits<{ summary: [v: { total: number; need: number } | 'error'] }>()
const ui = useSettingsUiStore()
const hub = usePluginsHub({ onSummary: (v) => emit('summary', v), beforeLeave: () => ui.close() })
const { list, failed, selId, sel, byId, view, viewKey, mainOpen, show, back, pick, narrowBack, query, groups, say, load, act, setPolicy, onSaved, onConfirmed, onSignedIn } = hub
// 页签外壳没有总览：没选中时选第一项。
hub.mount(() => { if (!sel.value) selId.value = groups.value[0]?.items[0]?.installId ?? '' })

const iconOf = (p: PluginView) => (p.kind === 'custom_guide' ? '/icons/wb/doc.svg' : p.kind === 'custom_tools' ? '/icons/wb/plug-own.svg' : '/icons/wb/plugin.svg')
const empty = computed(() => !!list.value && list.value.length === 0 && view.value.v === 'detail')
const emptyLines = computed(() => { const x = pt('plugins.empty'); const i = x.search(/[。.]\s*/); return i < 0 ? [x] : [x.slice(0, i + 1), x.slice(i + 1).trim()] })
</script>

<template>
  <div class="sp" data-testid="settings-plugins" :class="{ 'main-open': mainOpen }">
    <section class="sp-intro">
      <div class="sp-titlebar">
        <h3>{{ pt('plugins.nav') }}</h3>
        <!-- 次要按钮样式：主按钮留给右栏当前视图，任一时刻整页只有一个主按钮（空态时空态里那个是唯一的主按钮）。 -->
        <button v-if="list?.length" type="button" class="wb-btn sp-add" :aria-pressed="view.v === 'add'" data-testid="plugins-add" @click="show({ v: 'add', tab: 'find', category: 'all' })"><span class="sp-plus" aria-hidden="true">+</span>{{ pt('plugins.add') }}</button>
      </div>
      <p>{{ pt('plugins.intro') }}</p>
    </section>

    <div v-if="!list && !failed" class="sp-skel" aria-busy="true" :aria-label="pt('plugins.loading')"><span v-for="i in 4" :key="i" class="sp-skel-row" /></div>
    <div v-else-if="failed" class="sp-fail" role="alert" data-testid="plugins-load-failed">
      <span>{{ pt('plugins.loadFailed') }}</span>
      <button type="button" class="wb-btn" @click="load">{{ pt('plugins.retry') }}</button>
    </div>

    <!-- 空态：替换两栏本身（不是插入的提示） -->
    <div v-else-if="empty" class="sp-empty" data-testid="plugins-empty">
      <span class="sp-empty-ico" style="--src: url(/icons/wb/plugin.svg)" aria-hidden="true"></span>
      <p><span v-for="(l, i) in emptyLines" :key="i" class="sp-line">{{ l }}</span></p>
      <button type="button" class="wb-btn primary" @click="show({ v: 'add', tab: 'find', category: 'all' })">{{ pt('plugins.add') }}</button>
    </div>

    <div v-else class="sp-cols">
      <aside class="sp-side" :aria-label="pt('plugins.listLabel')">
        <label class="sp-search"><span class="wb-ico" style="--src: url(/icons/wb/search.svg)" aria-hidden="true"></span><input v-model="query" type="search" :placeholder="pt('plugins.search')" :aria-label="pt('plugins.search')" data-testid="plugins-search" /></label>
        <ul class="sp-list" data-testid="plugins-list">
          <template v-for="g in groups" :key="g.key">
            <li class="sp-group">{{ pt(`plugins.group.${g.key}`) }}<span class="cnt">{{ g.items.length }}</span></li>
            <li v-for="x in g.items" :key="x.installId">
              <button type="button" class="sp-item" :class="{ on: selId === x.installId }" :aria-current="selId === x.installId ? 'true' : undefined" :data-testid="`plugins-item-${x.installId}`" @click="pick(x.installId)">
                <span class="sp-ico" :style="{ '--src': `url(${iconOf(x)})` }" aria-hidden="true"></span>
                <span class="sp-txt">
                  <span class="sp-name"><b>{{ lt(x.name) }}</b><span v-if="pluginStatus(x).cls !== 'ok'" class="wb-tag sp-tag" :class="pluginStatus(x).cls">{{ pluginStatus(x).text }}</span></span>
                  <span class="sp-meta">{{ railMeta(x) }}</span>
                </span>
              </button>
            </li>
          </template>
          <li v-if="!groups.length" class="sp-none">{{ pt('plugins.noMatch') }}</li>
        </ul>
      </aside>

      <section class="sp-main" data-testid="plugins-main" :data-view="view.v">
        <button type="button" class="sp-narrow-back" @click="narrowBack"><span aria-hidden="true">‹</span>{{ pt('plugins.all') }}</button>
        <PluginAddFlow
          v-if="view.v === 'add'" :key="`a${viewKey}`" :tab="view.tab" :category="view.category" :confirm="view.confirm"
          @back="back" @installed="(id, name) => onSaved(id, name, 'plugins.toast.installed')" @own="(w) => show({ v: w })"
        />
        <PluginServiceForm
          v-else-if="view.v === 'service'" :key="`s${viewKey}`" :plugin="byId(view.id)" :focus="view.focus"
          @back="back" @saved="(id, name) => onSaved(id, name, view.v === 'service' && view.id ? 'plugins.toast.saved' : 'plugins.toast.added')"
        />
        <PluginGuideForm
          v-else-if="view.v === 'guide'" :key="`g${viewKey}`" :plugin="byId(view.id)"
          @back="back" @saved="(id, name) => onSaved(id, name, view.v === 'guide' && view.id ? 'plugins.toast.saved' : 'plugins.toast.added')"
        />
        <PluginSignIn v-else-if="view.v === 'signin' && byId(view.id)" :key="`i${viewKey}`" :plugin="byId(view.id)!" @back="back" @done="onSignedIn" />
        <PluginConfirmPane v-else-if="view.v === 'confirm' && byId(view.id)" :key="`c${viewKey}`" :kind="view.kind" :plugin="byId(view.id)!" @back="back" @done="onConfirmed" />
        <template v-else-if="sel">
          <PluginGuideDetail v-if="sel.kind === 'custom_guide'" :key="`dg${sel.installId}`" :plugin="sel" @act="act" />
          <PluginDetail v-else :key="`d${sel.installId}`" :plugin="sel" @act="act" @policy="setPolicy" @card="(l) => say(pt('plugins.toast.cardAction', { action: l }), 'info')" />
        </template>
        <p v-else class="sp-pick">{{ pt('plugins.pickOne') }}</p>
      </section>
    </div>
  </div>
</template>

<style scoped>
/* 占满设置弹框右侧内容区的高度：两栏各自滚动，标题行不动。 */
.sp { display: flex; flex-direction: column; gap: 12px; height: 100%; min-height: 0; min-width: 0; container-type: inline-size; }
.sp-intro { flex: none; }
/* 标题行与说明：与设置 · 守则（.sr-titlebar / .sr-intro）同一种 */
.sp-titlebar { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 4px; }
.sp-intro h3 { margin: 0; color: var(--ink); font-size: 15px; }
.sp-add { display: inline-flex; align-items: center; gap: 4px; }
.sp-add[aria-pressed='true'] { border-color: var(--azure); color: var(--azure-ink); background: var(--azure-wash); }
.sp-plus { font-size: 15px; line-height: 1; }
.sp-intro p { margin: 0; color: var(--ink-2); font-size: 13px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.sp-skel { display: grid; gap: 8px; max-width: 300px; }
.sp-skel-row { height: 46px; border-radius: 8px; background: linear-gradient(90deg, var(--paper-2), var(--line-2), var(--paper-2)); background-size: 200% 100%; animation: sp-shimmer 1.4s ease-in-out infinite; }
@keyframes sp-shimmer { from { background-position: 100% 0; } to { background-position: -100% 0; } }
@media (prefers-reduced-motion: reduce) { .sp-skel-row { animation: none; } }
.sp-fail { display: flex; align-items: center; gap: 10px; color: var(--ink-2); font-size: 13px; }

.sp-empty { flex: 1; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 12px; min-height: 280px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); color: var(--ink-2); font-size: 13px; text-align: center; }
.sp-empty p { max-width: 24em; margin: 0; line-height: 1.7; line-break: strict; text-wrap: pretty; }
.sp-line { display: block; }
.sp-empty-ico { width: 40px; height: 40px; background: var(--azure); opacity: .8; -webkit-mask: var(--src) center/contain no-repeat; mask: var(--src) center/contain no-repeat; }

.sp-cols { flex: 1 1 auto; min-height: 0; display: grid; grid-template-columns: 280px minmax(0, 1fr); gap: 14px; }
.sp-side { display: flex; flex-direction: column; gap: 10px; min-height: 0; }
.sp-search { flex: none; display: flex; align-items: center; gap: 8px; height: 32px; padding: 0 10px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); color: var(--ink-faint); box-sizing: border-box; }
.sp-search:focus-within { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.sp-search input { flex: 1; min-width: 0; border: 0; outline: 0; background: none; font: inherit; font-size: 13px; color: var(--ink); }
/* 筛选胶囊：与设置 · 守则的场景筛选（.sr-chip）同一种 */
.sp-chips { flex: none; display: flex; flex-wrap: wrap; gap: 6px; }
.sp-chip { padding: 3px 10px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper); color: var(--ink-2); font: inherit; font-size: 12px; white-space: nowrap; cursor: pointer; font-variant-numeric: tabular-nums; transition: border-color .15s ease, background-color .15s ease; }
.sp-chip:hover { border-color: var(--azure-soft); }
.sp-chip[aria-pressed='true'] { border-color: var(--azure); background: var(--azure-wash); color: var(--azure-ink); }
.sp-chip:focus-visible, .sp-item:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
/* 列表：外框与设置 · 守则的列表（.sr-list）同一种；选中态与设置左导航（.sd-nav-item.on）同一种淡蓝底 */
.sp-list { flex: 1 1 auto; min-height: 0; overflow-y: auto; margin: 0; padding: 4px; list-style: none; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); }
.sp-item { display: flex; align-items: flex-start; gap: 10px; width: 100%; padding: 8px 10px; border: 0; border-radius: 8px; background: none; font: inherit; color: var(--ink); text-align: left; cursor: pointer; }
.sp-item:hover { background: var(--paper-3); }
.sp-item.on { background: var(--azure-wash); }
.sp-ico { flex: none; width: 15px; height: 15px; margin-top: 2px; background: var(--ink-2); -webkit-mask: var(--src) center/contain no-repeat; mask: var(--src) center/contain no-repeat; }
.sp-item.on .sp-ico { background: var(--azure-strong); }
.sp-txt { display: flex; flex-direction: column; gap: 2px; min-width: 0; flex: 1; }
.sp-name { display: flex; align-items: center; gap: 6px; min-width: 0; }
.sp-name b { flex: 1; min-width: 0; font-size: 13px; font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sp-item.on .sp-name b { color: var(--azure-strong); }
.sp-tag { flex: none; font-size: 11px; padding: 0 7px; }
.sp-meta { font-size: 12px; color: var(--ink-faint); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sp-group { display: flex; align-items: center; gap: 6px; padding: 10px 10px 4px; color: var(--ink-faint); font-size: 11.5px; font-weight: 600; }
.sp-group .cnt { font-weight: 400; font-variant-numeric: tabular-nums; }
.sp-none { padding: 18px 8px; color: var(--ink-faint); font-size: 12.5px; text-align: center; }

/* 右栏：一张卡，自己滚动；标题行在卡内 */
.sp-main { min-height: 0; overflow-y: auto; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); }
.sp-pick { margin: 40px 0; text-align: center; color: var(--ink-faint); font-size: 13px; }
.sp-narrow-back { display: none; }

/* 窄宽度：单栏。列表 ↔ 右栏视图 */
@container (max-width: 640px) {
  .sp-cols { grid-template-columns: minmax(0, 1fr); }
  .sp:not(.main-open) .sp-main { display: none; }
  .sp.main-open .sp-side { display: none; }
  .sp-narrow-back { display: inline-flex; align-items: center; gap: 4px; margin: 10px 12px 0; padding: 2px 8px 2px 4px; border: 0; border-radius: 7px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; cursor: pointer; }
  .sp-narrow-back:hover { background: var(--paper-3); }
}
</style>
