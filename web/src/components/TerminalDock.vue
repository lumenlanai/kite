<script setup lang="ts">
import { computed, nextTick, ref } from 'vue'
import { useRouter } from 'vue-router'
import { t, tn } from '../i18n'
import { TAB_LIMIT, targetKey, terminalColor, terminalEndedText, terminalStatus, useTerminalDockStore, type TermTab } from '../stores/terminalDock'
import AnchoredPopover from './AnchoredPopover.vue'
import ConfirmDialog from './ConfirmDialog.vue'
import DialogMotion from './DialogMotion.vue'
import HostKeyDialog from './devices/HostKeyDialog.vue'
import TerminalView from './TerminalView.vue'

const dock = useTerminalDockStore()
const router = useRouter()
const plus = ref<HTMLElement | null>(null)
const end = ref<HTMLElement | null>(null)
const tabs = ref<HTMLElement | null>(null)
const multiTarget = computed(() => new Set(dock.tabs.map((tab) => targetKey(tab.target))).size > 1)
const confirmParams = computed((): Record<string, string | number> => {
  const tab = dock.confirmation?.tab
  return tab ? { dir: dock.tabLabel(tab), name: dock.targetName(tab.target) } : { n: dock.confirmation?.count ?? 0 }
})

async function tabKey(event: KeyboardEvent) {
  if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key) || !dock.tabs.length) return
  if (!(event.target instanceof HTMLElement) || event.target.getAttribute('role') !== 'tab') return
  const index = dock.tabs.findIndex((tab) => tab.id === dock.active)
  const count = dock.tabs.length
  const next = event.key === 'Home' ? 0 : event.key === 'End' ? count - 1
    : (index + (event.key === 'ArrowLeft' ? count - 1 : 1)) % count
  dock.active = dock.tabs[next]!.id
  event.preventDefault()
  await nextTick()
  tabs.value?.querySelector<HTMLElement>('[aria-selected="true"]')?.focus()
}
function fixLogin(tab: TermTab) {
  if (tab.target.kind === 'device') return
  dock.collapse()
  void router.push({ path: '/devices', query: { server: tab.target.serverId } })
}
function trustHost(server: NonNullable<typeof dock.hostKey>['server']) {
  const tab = dock.tabs.find((item) => item.id === dock.hostKey?.tabId)
  dock.hostKey = undefined
  if (tab) dock.retry(tab, server)
}
</script>

<template>
  <Teleport to="body">
    <DialogMotion :open="dock.open && !!dock.tabs.length" class="td-mask" data-testid="term-dock">
      <div class="td" :class="{ full: dock.full }" role="dialog" aria-modal="true" :aria-label="t('terminal.title')">
        <header class="td-h" data-testid="term-dock-head">
          <i class="wb-ico td-ico" style="--src: url(/icons/wb/terminal.svg)" aria-hidden="true"></i>
          <div class="td-t">
            <h2 data-testid="term-dock-title">{{ dock.activeTab ? dock.targetName(dock.activeTab.target) : '' }}</h2>
            <span v-if="dock.activeTab" class="td-sub"><i class="td-dot" :data-p="dock.activeTab.suspended ? 'suspended' : dock.activeTab.phase"></i>{{ terminalStatus(dock.activeTab) }}</span>
          </div>
          <span ref="end" class="td-b-anchor">
            <button type="button" class="wb-btn td-b" data-testid="term-dock-end-all"
              :aria-label="t(dock.openTabs.length > 1 ? 'terminal.endAll' : 'terminal.end')"
              :disabled="!dock.openTabs.length || !!dock.ending.size" @click="dock.askEnd()">
              <span class="td-bt">{{ t(dock.openTabs.length > 1 ? 'terminal.endAll' : 'terminal.end') }}</span><span class="td-bi" aria-hidden="true">⏻</span>
            </button>
          </span>
          <AnchoredPopover :open="dock.open && !!dock.endFailures" :anchor="end" placement="bottom-end" role="tooltip" :width="260"
            :restore-focus="false" initial-focus="none" :label="t('terminal.end')" testid="term-dock-end-failure" @close="dock.endFailures = 0">
            <p class="td-tip">{{ tn('terminal.endFailures', dock.endFailures, { n: dock.endFailures }) }}</p>
          </AnchoredPopover>
          <button type="button" class="wb-btn td-b icon" :aria-label="t(dock.full ? 'terminal.exitFull' : 'terminal.full')" data-testid="term-dock-full" @click="dock.full = !dock.full">{{ dock.full ? '⤡' : '⤢' }}</button>
          <button type="button" class="wb-btn td-b icon" :title="t('terminal.hide')" :aria-label="t('terminal.hide')" data-testid="term-dock-hide" @click="dock.collapse()">×</button>
        </header>
        <div class="td-tabs" data-testid="term-dock-tabs">
          <div ref="tabs" class="td-tabs-in" role="tablist" :aria-label="t('terminal.title')" @keydown="tabKey">
            <div v-for="tab in dock.tabs" :key="tab.id" class="td-tab"
              :class="{ on: tab.id === dock.active, dead: tab.phase !== 'live' && tab.phase !== 'connecting' }"
              :style="{ '--tc': terminalColor(tab.color) }" :title="dock.tabTitle(tab)" data-testid="term-dock-tab" @click="dock.active = tab.id">
              <button type="button" role="tab" class="td-tab-select" :aria-selected="tab.id === dock.active"
                :aria-controls="`terminal-panel-${tab.id}`" :id="`terminal-tab-${tab.id}`"
                :tabindex="tab.id === dock.active ? 0 : -1" @click="dock.active = tab.id">
                <i class="td-tab-c" aria-hidden="true"></i>
                <span v-if="multiTarget" class="td-tab-s">{{ dock.targetName(tab.target) }}</span>
                <span class="td-tab-n">{{ dock.tabLabel(tab) }}</span>
              </button>
              <button type="button" class="td-tab-x" data-testid="term-dock-tab-close" :disabled="dock.ending.has(tab.id)"
                :aria-label="tab.phase === 'live' ? t('terminal.endNamed', { dir: dock.tabLabel(tab) }) : t('terminal.closeTab')" @click.stop="dock.askEnd(tab)">×</button>
            </div>
          </div>
          <button ref="plus" type="button" class="td-plus" :class="{ off: dock.openTabs.length >= TAB_LIMIT }"
            :aria-label="t('terminal.plus')" :title="t('terminal.plus')" data-testid="term-dock-add"
            @click="dock.activeTab && dock.startNew(dock.activeTab.target)">+</button>
          <AnchoredPopover :open="dock.open && dock.limitTip" :anchor="plus" placement="bottom-end" role="tooltip" :width="260"
            :restore-focus="false" initial-focus="none" :label="t('terminal.title')" testid="term-dock-limit" @close="dock.limitTip = false">
            <p class="td-tip">{{ t('terminal.limit') }}</p>
          </AnchoredPopover>
        </div>
        <div class="td-body" data-testid="term-dock-body">
          <div v-for="tab in dock.tabs" v-show="tab.id === dock.active" :id="`terminal-panel-${tab.id}`" :key="tab.id"
            class="td-pane" :data-p="tab.phase" role="tabpanel" :aria-labelledby="`terminal-tab-${tab.id}`">
            <TerminalView v-if="tab.sid" :key="tab.sid" :session-id="tab.sid"
              :active="dock.open && tab.id === dock.active" watch-when-active />
            <div v-if="tab.phase === 'connecting'" class="td-state"><span class="td-spin"></span><p>{{ t('terminal.connecting', { name: dock.targetName(tab.target) }) }}</p></div>
            <div v-else-if="tab.phase !== 'live' && tab.phase !== 'ended'" class="td-state" data-testid="term-dock-failed">
              <b>{{ t(`terminal.${tab.phase}`, { name: dock.targetName(tab.target) }) }}</b>
              <p>{{ tab.phase === 'unreachable' ? t('terminal.unreachable.detail') : tab.phase === 'credential' ? t('terminal.credential.detail') : tab.error }}</p>
              <div class="td-acts">
                <button type="button" class="wb-btn" @click="dock.removeTab(tab)">{{ t('terminal.closeTab') }}</button>
                <button v-if="tab.phase === 'credential'" type="button" class="wb-btn primary" @click="fixLogin(tab)">{{ t('terminal.update') }}</button>
                <button v-else type="button" class="wb-btn primary" @click="dock.retry(tab)">{{ t('terminal.retry') }}</button>
              </div>
            </div>
            <div v-if="tab.phase === 'ended'" class="td-endbar" data-testid="term-dock-ended">
              <span>{{ terminalEndedText(tab.endCode) }}</span>
              <button type="button" class="wb-btn sm" @click="dock.removeTab(tab)">{{ t('terminal.closeEnded') }}</button>
              <button type="button" class="wb-btn sm primary" @click="dock.retry(tab)">{{ t('terminal.reconnect') }}</button>
            </div>
          </div>
        </div>
      </div>
    </DialogMotion>
    <ConfirmDialog :open="!!dock.confirmation" :title="t(dock.confirmation?.tab ? 'terminal.confirm.one' : 'terminal.confirm.all', confirmParams)"
      :message="t(dock.confirmation?.tab ? 'terminal.confirm.one.body' : 'terminal.confirm.all.body', confirmParams)"
      :confirm-label="t(dock.confirmation?.tab ? 'terminal.end' : 'terminal.confirm.all.button', confirmParams)"
      :cancel-label="t('terminal.keep')" danger @confirm="dock.confirmEnd()" @cancel="dock.confirmation = undefined" />
    <HostKeyDialog v-if="dock.hostKey" :server="dock.hostKey.server" :facts="dock.hostKey.facts" :changed="dock.hostKey.changed"
      @trusted="trustHost" @close="dock.hostKey = undefined" />
  </Teleport>
</template>

<style scoped>
.td-mask { --kd-z: var(--z-dialog); }
.td-b-anchor { display: inline-flex; flex: none; }
.td-tab-select { display: flex; align-items: center; gap: 7px; min-width: 0; height: 100%; padding: 0; border: 0; background: transparent; color: inherit; font: inherit; cursor: pointer; }
.td { box-sizing: border-box; width: min(1120px, calc(100vw - 40px)); height: min(720px, calc(100dvh - 40px)); display: flex; flex-direction: column; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 14px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); overflow: hidden; }
.td.full { width: 100vw; height: 100dvh; border-radius: 0; }
.td-h { flex: none; display: flex; align-items: center; gap: 10px; height: 56px; padding: 0 12px 0 16px; box-sizing: border-box; }
.td-ico { width: 18px; height: 18px; flex: none; }
.td-t { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 1px; }
.td-t h2 { margin: 0; font-size: 15px; font-weight: 650; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.td-sub { display: flex; align-items: center; gap: 6px; font-size: 12px; color: var(--ink-faint); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.td-dot { width: 7px; height: 7px; border-radius: 50%; background: var(--ink-faint); flex: none; }
.td-dot[data-p='live'] { background: var(--teal-ink); }
.td-dot[data-p='unreachable'], .td-dot[data-p='credential'] { background: var(--verm-ink); }
.td-b { flex: none; height: 30px; padding: 0 10px; white-space: nowrap; }
.td-b.icon { width: 32px; padding: 0; font-size: 16px; }
.td-bi { display: none; }
.td-b[data-testid='term-dock-end-all']:hover:not(:disabled) { border-color: var(--verm-ink); color: var(--verm-ink); }
.td-b:disabled { opacity: .45; cursor: not-allowed; }
/* 标签栏 */
.td-tabs { flex: none; position: relative; display: flex; align-items: flex-end; gap: 4px; height: 38px; box-sizing: border-box; padding: 0 10px; border-bottom: 1px solid var(--line); background: var(--paper); }
.td-tabs-in { flex: 0 1 auto; min-width: 0; display: flex; align-items: flex-end; gap: 4px; height: 100%; overflow-x: auto; overflow-y: hidden; scrollbar-width: none; }
.td-tabs-in::-webkit-scrollbar { display: none; }
.td-tab { position: relative; flex: none; display: flex; align-items: center; gap: 7px; height: 31px; max-width: 200px; box-sizing: border-box; padding: 0 4px 0 11px; border: 1px solid transparent; border-bottom: 0; border-radius: 8px 8px 0 0; color: var(--ink-2); font-size: 12.5px; cursor: pointer; user-select: none; }
.td-tab:hover { background: var(--paper-3); }
/* 选中：抬成弹框底色，顶上 2px 标签色；未选中只留色点 */
.td-tab.on { background: var(--paper-2); border-color: var(--line); color: var(--ink); font-weight: 600; margin-bottom: -1px; height: 32px; }
.td-tab.on::before { content: ''; position: absolute; left: -1px; right: -1px; top: -1px; height: 2px; border-radius: 8px 8px 0 0; background: var(--tc); }
.td-tab-c { width: 8px; height: 8px; border-radius: 50%; background: var(--tc); flex: none; }
.td-tab.dead .td-tab-c { background: transparent; box-shadow: inset 0 0 0 1.5px var(--tc); }
.td-tab.dead .td-tab-n { color: var(--ink-2); text-decoration: line-through; text-decoration-color: var(--line); }
.td-tab-s { flex: 0 1 auto; min-width: 0; max-width: 72px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink-2); font-size: 11.5px; font-weight: 400; }
.td-tab-n { flex: 0 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-family: var(--mono); font-size: 12px; }
.td-tab-x { flex: none; width: 20px; height: 20px; display: grid; place-items: center; padding: 0; border: 0; border-radius: 5px; background: none; color: var(--ink-2); font-size: 15px; line-height: 1; cursor: pointer; }
.td-tab-x:hover { background: var(--line-2); color: var(--ink); }
.td-plus { flex: none; align-self: center; width: 28px; height: 26px; padding: 0; border: 1px solid transparent; border-radius: 7px; background: none; color: var(--ink-2); font-size: 17px; line-height: 1; cursor: pointer; }
.td-plus:hover:not(.off) { background: var(--paper-3); color: var(--azure-ink); }
.td-plus.off { opacity: .45; cursor: not-allowed; }
.td-tip { margin: 0; padding: 9px 11px; font-size: 12.5px; line-height: 1.55; color: var(--ink-2); }
.td-body { position: relative; flex: 1; min-height: 0; display: flex; background: var(--paper); }
.td-pane { position: relative; flex: 1; min-width: 0; display: flex; }
.td-pane > :deep(*:not(.td-state):not(.td-endbar)) { flex: 1; min-width: 0; }
.td-state { position: absolute; inset: 0; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 8px; padding: 24px; text-align: center; color: var(--ink); background: var(--paper); }
.td-state b { font-size: 15px; }
.td-state p { margin: 0; max-width: 420px; font-size: 13px; line-height: 1.6; color: var(--ink-2); }
.td-acts { display: flex; gap: 8px; margin-top: 8px; }
.td-spin { width: 20px; height: 20px; border: 2px solid var(--line); border-top-color: var(--azure); border-radius: 50%; animation: td-turn .8s linear infinite; }
@keyframes td-turn { to { transform: rotate(360deg); } }
.td-endbar { position: absolute; left: 50%; bottom: 16px; transform: translateX(-50%); display: flex; align-items: center; gap: 10px; padding: 8px 10px 8px 14px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); color: var(--ink); font-size: 13px; box-shadow: 0 10px 24px -14px rgba(var(--shadow-rgb), .5); max-width: calc(100% - 32px); box-sizing: border-box; flex-wrap: wrap; justify-content: center; }
.wb-btn.sm { min-height: 28px; padding: 3px 10px; font-size: 12.5px; }
/* 窄屏：整屏铺开，头部按钮只留图标；标签栏同样 38 高、横向滚 */
@media (max-width: 680px) {
  .td, .td.full { width: 100vw; height: 100dvh; border-radius: 0; border: 0; }
  .td-b:not(.icon) { width: 32px; padding: 0; font-size: 15px; }
  .td-bt { display: none; }
  .td-bi { display: inline; }
  .td-b.icon[data-testid='term-dock-full'] { display: none; }
  .td-tab { max-width: 132px; }
}
</style>
