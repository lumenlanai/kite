<script setup lang="ts">
// 统一设置弹框：一个齿轮，一个弹框，左 tab 右内容。
//
// 收编前设置项散落四处（用户 2026-07-15 反馈「设置项被藏得到处都是」），且顶栏齿轮打开的根本不是设置——
// 是「终端外观」弹窗，即产品里最像设置的入口被一个具体功能占用（入口语义错位）。本弹框把六组设置
// （外观 / 自动问候 / 通知 / 安全 / 隐私 / 关于）收进来，齿轮终于名副其实。
//
// 两栏骨架对齐 MachineSettingsModal（用户要求「样式参考机器设置」）：左导航带实时摘要 + 右侧独立滚动 +
// v-show 保编辑态 + ≤720px 导航转横排。
// **但底部不设跨 tab 的「取消/保存」**——机器设置是单一对象的事务提交（攒够改动一次 PUT），而本弹框
// 六个 tab 的保存语义互不相同：外观改即热更新（加保存按钮反而是倒退）、自动问候自己整体保存、通知是列表
// CRUD（「保存」没有单一对象可指）、安全走 challenge 弹层、隐私各动作独立高危（不该被「保存」批量触发）。
// 故借骨架、不借事务模型。
// 底部是**统一动作栏**：固定的「关闭」+ 当前 tab 自己 teleport 进来的主操作（见 footActions.ts）。
// 此前各 tab 的按钮留在滚动内容里，保存浮在窗体中部、关闭在窗体底部，一上一下（用户 2026-07-24 反馈）。
import { computed, onBeforeUnmount, onMounted, provide, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { settingsTabVisible } from '@lumenlanai/kite-web/surface'
import { pluginSettingsTab, SURFACE, surfaceComponent } from '@lumenlanai/kite-web/surface'
import { useSettingsUiStore, type SettingsTab } from '../../stores/settingsUi'
import { useFleetStore } from '../../stores/fleet'
import { useAppsStore } from '../../stores/apps'
import { pluginStatus } from '../plugins/pluginText'
import { countCustomApprovalModes } from '../../util/approvalSummary'
import SettingsAppearance from './SettingsAppearance.vue'
import SettingsDispatchPolicy from './SettingsDispatchPolicy.vue'
import SettingsRules from './SettingsRules.vue'
import SettingsApproval from './SettingsApproval.vue'
import SettingsSayHi from './SettingsSayHi.vue'
import SettingsNotify from './SettingsNotify.vue'
import AgentAccessView from '../../views/AgentAccessView.vue'
import SettingsApps from './SettingsApps.vue'
import SettingsPlugins from './SettingsPlugins.vue'
import { useWebCapsStore } from '../../stores/webCaps'
import SettingsVault from './SettingsVault.vue'
import SettingsMemory from './SettingsMemory.vue'
import SettingsSecurity from './SettingsSecurity.vue'
import SettingsPrivacy from './SettingsPrivacy.vue'
import SettingsAbout from './SettingsAbout.vue'
import { settingsFootSlot } from './footActions'
import DialogMotion from '../DialogMotion.vue'
import { t } from '../../i18n'

const ui = useSettingsUiStore()
// 「已连接的应用」这一栏的内容由版本给（团队版没有这一栏）。
const SettingsConnections = surfaceComponent(SURFACE.settingsConnections)
const fleet = useFleetStore()
const appsStore = useAppsStore()
const { activeTab } = storeToRefs(ui)

// 弹出 / 收回的动效交给 DialogMotion（从齿轮长出来、收回到齿轮；所有关闭方式都只是 ui.close()，走同一个离场）。
// 这里只补两件壳层事：Esc 关闭、切分页的轻过渡。
//
// Esc：窗口级监听，和别的弹框一致；但上面若还盖着别的模态框（确认框 / 口令框），这一下归它们，
// 不能一键把两层都关掉。判「还有别的模态框」只数**看得见**的：通知抽屉常驻在 DOM 里（收起时不可见），
// 它也带 aria-modal，直接数个数会让 Esc 永远失灵。
const shell = ref<{ $el: HTMLElement } | null>(null)
function anotherModalVisible(): boolean {
  const mine = shell.value?.$el
  return Array.from(document.querySelectorAll<HTMLElement>('[aria-modal="true"]')).some(
    (el) => !mine?.contains(el) && (typeof el.checkVisibility !== 'function' || el.checkVisibility()),
  )
}
function escClosable(e: KeyboardEvent): boolean {
  return e.key === 'Escape' && !e.defaultPrevented && ui.open && !anotherModalVisible()
}
// 焦点在弹框里：等弹框内部先处理（下拉菜单的 Esc 只收菜单），没人接手才在冒泡阶段关弹框。
function onKeydown(e: KeyboardEvent) {
  if (escClosable(e)) ui.close()
}
// 焦点落在弹框外（深链打开时终端随后抢走了焦点）：弹框开着就是模态，Esc 归它——
// 在捕获阶段接下并拦住，否则这一下会落到下面的终端里变成一个 ESC 发给 agent。
function onKeydownCapture(e: KeyboardEvent) {
  const mine = shell.value?.$el
  if (mine && e.target instanceof Node && mine.contains(e.target)) return
  if (!escClosable(e)) return
  e.stopPropagation()
  ui.close()
}
onMounted(() => {
  window.addEventListener('keydown', onKeydown)
  window.addEventListener('keydown', onKeydownCapture, true)
})
onBeforeUnmount(() => {
  window.removeEventListener('keydown', onKeydown)
  window.removeEventListener('keydown', onKeydownCapture, true)
})

// 切分页才播轻过渡；弹框刚打开时的首屏内容不播（不拖慢首屏出现，也免得和弹出动画叠在一起）。
const swapped = ref(false)
watch(activeTab, () => (swapped.value = true))

// 底部动作栏挂载点：当前 tab 的主操作 teleport 到这里（DOM 顺序在「关闭」之前，主操作居其左）。
const footSlot = ref<HTMLElement | null>(null)
provide(settingsFootSlot, footSlot)

// 子 tab 上报的实时摘要数据（左导航副标题用）。三态：
//   null    = 尚未上报（真·加载中）
//   'error' = 子组件拉取失败（诚实显「加载失败」——不得继续显「加载中」或「0 个」，那是对已失败的请求撒谎）
//   值      = 已知
const channelCount = ref<number | 'error' | null>(null)
const connectionCount = ref<number | 'error' | null>(null)
const hasPin = ref<boolean | 'error' | null>(null)
// 记忆：摘要说的是上下文层开没开——事实层一直在，没有可报的开关。
const memoryContextOn = ref<boolean | 'error' | null>(null)
const sayHiCount = ref<number | 'error' | null>(null)
const dispatchTierCount = ref<number | 'error' | null>(null)
const ruleCount = ref<number | 'error' | null>(null)
// 应用 / 插件：总数与需要你处理的个数。
const appSum = ref<{ total: number; need: number } | 'error' | null>(null)
const pluginSum = ref<{ total: number; need: number } | 'error' | null>(null)
// 应用默认停在「全部」不拉已下载列表；沿用顶栏已有的应用轻量状态，没有也不发首屏请求。
const appSummary = computed(() => {
  if (appSum.value !== null) return appSum.value
  if (!appsStore.loaded) return null
  return {
    total: appsStore.apps.length,
    need: appsStore.apps.filter((a) => a.state !== 'disabled' && ['bad', 'warn'].includes(pluginStatus(a.plugin).cls)).length,
  }
})
// 保险箱：同上。两页说的是同一批连接，一页改了另一页就重读。
const vaultSum = ref<{ total: number; need: number } | 'error' | null>(null)
const bump = (tab: SettingsTab) => (reloadKeys.value = { ...reloadKeys.value, [tab]: (reloadKeys.value[tab] ?? 0) + 1 })
watch(() => ui.activeTab, (tab) => { if (tab === 'vault' && mountedTabs.value.has('vault')) bump('vault') })
const approvalCustomCount = computed(() => countCustomApprovalModes(fleet.machines))
const appVersion = __APP_VERSION__

// 只加载当前标签页，避免一次加载全部设置。
//
// 原先九个面板一次全挂上，打开设置就同时发出八个需要鉴权的读请求。用户十有八九只是来改一项，
// 另外七发全是白打；票一过期，这八发还会同一瞬间集体撞门，把失败计数直接顶到阈值。
// 现在面板首次被点开才挂载；挂上之后**不再卸载**，所以填了一半的表单切走再切回来照样在。
const mountedTabs = ref(new Set<SettingsTab>([activeTab.value]))
watch(activeTab, (tab) => mountedTabs.value.add(tab), { immediate: true })

// 加载失败的面板再次点开时整块重挂 = 重新拉一次（键一变 Vue 就重建组件）。
// 懒加载不能顺手把「失败了还能再试」弄丢：以前失败只能关掉设置再开一次，现在点回来就重试。
const reloadKeys = ref<Partial<Record<SettingsTab, number>>>({})
const failedSummary = computed<Partial<Record<SettingsTab, boolean>>>(() => ({
  sayHi: sayHiCount.value === 'error',
  dispatchPolicy: dispatchTierCount.value === 'error',
  rules: ruleCount.value === 'error',
  apps: appSum.value === 'error',
  plugins: pluginSum.value === 'error',
  vault: vaultSum.value === 'error',
  notify: channelCount.value === 'error',
  connections: connectionCount.value === 'error',
  security: hasPin.value === 'error',
  memory: memoryContextOn.value === 'error',
}))
function clearSummary(tab: SettingsTab) {
  if (tab === 'sayHi') sayHiCount.value = null
  else if (tab === 'dispatchPolicy') dispatchTierCount.value = null
  else if (tab === 'rules') ruleCount.value = null
  else if (tab === 'apps') appSum.value = null
  else if (tab === 'plugins') pluginSum.value = null
  else if (tab === 'vault') vaultSum.value = null
  else if (tab === 'notify') channelCount.value = null
  else if (tab === 'connections') connectionCount.value = null
  else if (tab === 'security') hasPin.value = null
  else if (tab === 'memory') memoryContextOn.value = null
}
function selectTab(tab: SettingsTab) {
  if (failedSummary.value[tab]) {
    clearSummary(tab)
    reloadKeys.value[tab] = (reloadKeys.value[tab] ?? 0) + 1
  }
  ui.switchTab(tab)
}

// 摘要四态收敛到一处，避免每个 tab 各写一遍判断。
//   未进过该 tab → 显这项设置**是什么**（静态一句，不为一行副标题去打一发请求）
//   进过但没读到 → 加载中 / 加载失败，照旧诚实
function summarize<T>(tab: SettingsTab, idle: string, v: T | 'error' | null, render: (v: T) => string, idleWhileUnknown = false): string {
  if (!mountedTabs.value.has(tab)) return idle
  if (v === null) return idleWhileUnknown ? idle : t('common.loading')
  if (v === 'error') return t('common.loadFailed')
  return render(v as T)
}

const allNavItems = computed<{ key: SettingsTab; label: string; summary: string }[]>(() => [
  // 应用与插件排在前两项：应用是带界面的能力，插件是智能体用的能力与说明；有要你处理的事时摘要里就写出来。
  {
    key: 'apps',
    label: t('settings.tab.apps'),
    summary: summarize<{ total: number; need: number }>(
      'apps',
      t('settings.tab.appsSum'),
      appSummary.value,
      (v) => v.need
        ? t(v.total === 1 ? 'settings.tab.appsSumNeed.only' : v.need === 1 ? 'settings.tab.appsSumNeed.one' : 'settings.tab.appsSumNeed', { n: v.total, m: v.need })
        : t(v.total === 1 ? 'settings.tab.appsSumOn.one' : 'settings.tab.appsSumOn', { n: v.total }),
      true,
    ),
  },
  {
    key: 'plugins',
    label: t('settings.tab.plugins'),
    summary: summarize<{ total: number; need: number }>('plugins', t('settings.tab.pluginsSum'), pluginSum.value, (v) =>
      v.need ? t(v.total === 1 ? 'settings.tab.pluginsSumNeed.only' : v.need === 1 ? 'settings.tab.pluginsSumNeed.one' : 'settings.tab.pluginsSumNeed', { n: v.total, m: v.need }) : t(v.total === 1 ? 'settings.tab.pluginsSumOn.one' : 'settings.tab.pluginsSumOn', { n: v.total }),
    ),
  },
  {
    key: 'vault',
    label: t('vault.nav'),
    summary: summarize<{ total: number; need: number }>('vault', t('vault.sum'), vaultSum.value, (v) =>
      v.need ? t(v.need === 1 ? 'vault.sumNeed.one' : 'vault.sumNeed', { n: v.total, m: v.need }) : t('vault.sumOn', { n: v.total }),
    ),
  },
  { key: 'agents', label: t('agentAuth.nav'), summary: t('agentAccess.navSummary') },
  { key: 'appearance', label: t('settings.tab.appearance'), summary: t('settings.tab.appearanceSum') },
  {
    key: 'dispatchPolicy',
    label: t('settings.tab.dispatchPolicy'),
    summary: summarize<number>('dispatchPolicy', t('settings.tab.dispatchPolicySum'), dispatchTierCount.value, (n) =>
      n ? t('settings.tab.dispatchPolicySumOn', { n }) : t('settings.tab.dispatchPolicySum'),
    ),
  },
  {
    key: 'rules',
    label: t('settings.tab.rules'),
    summary: summarize<number>('rules', t('settings.tab.rulesSum'), ruleCount.value, (n) =>
      n ? t('settings.tab.rulesSumOn', { n }) : t('settings.tab.rulesSum'),
    ),
  },
  {
    key: 'approval',
    label: t('settings.tab.approval'),
    // 这一项**不进**懒加载判定：它的数由已在手的机群快照直接算出，零请求。
    // 跟着别的 tab 一起懒下去，只会让用户少看到一条免费且准确的信息，换不来任何节省。
    summary: approvalCustomCount.value
      ? t('settings.approval.sumN', { n: approvalCustomCount.value })
      : t('settings.approval.sumAll'),
  },
  {
    key: 'sayHi',
    label: t('settings.tab.sayHi'),
    summary: summarize<number>('sayHi', t('settings.tab.sayHiSumIdle'), sayHiCount.value, (n) =>
      n ? t('settings.tab.sayHiSumOn', { n }) : t('settings.tab.sayHiSumOff'),
    ),
  },
  {
    key: 'notify',
    label: t('settings.tab.notify'),
    summary: summarize<number>('notify', t('settings.tab.notifySumIdle'), channelCount.value, (n) =>
      t('settings.tab.notifySum', { n }),
    ),
  },
  {
    key: 'connections',
    label: t('settings.tab.connections'),
    summary: summarize<number>('connections', t('settings.tab.connectionsSumIdle'), connectionCount.value, (n) =>
      n ? t('settings.tab.connectionsSumOn', { n }) : t('settings.tab.connectionsSumOff'),
    ),
  },
  {
    key: 'memory',
    label: t('settings.tab.memory'),
    summary: summarize<boolean>('memory', t('settings.tab.memorySumIdle'), memoryContextOn.value, (on) =>
      on ? t('settings.tab.memorySumOn') : t('settings.tab.memorySumOff'),
    ),
  },
  {
    key: 'security',
    label: t('settings.tab.security'),
    summary: summarize<boolean>('security', t('settings.tab.securitySumIdle'), hasPin.value, (h) =>
      h ? t('settings.tab.securitySumOn') : t('settings.tab.securitySumOff'),
    ),
  },
  { key: 'privacy', label: t('settings.tab.privacy'), summary: t('settings.tab.privacySum') },
  { key: 'about', label: t('settings.tab.about'), summary: appVersion },
])
// 内网团队版没有打招呼、连接、隐私三页。
// 装了密钥保管应用时密钥都在那边，这里不再出「保险箱」。
const caps = useWebCapsStore()
// 弹框可能比顶栏先出来，由它自己问一次，不等别处。
if (!caps.answered) void caps.load()
watch(() => caps.mcpCredentialVault && activeTab.value === 'vault', (gone) => { if (gone) ui.switchTab('plugins') }, { immediate: true })
const navItems = computed(() => allNavItems.value.filter((i) => settingsTabVisible(i.key) && (i.key !== 'vault' || (caps.answered && !caps.mcpCredentialVault))))
</script>

<template>
  <DialogMotion
    ref="shell"
    class="sd-mask"
    data-testid="settings-dialog"
    :open="ui.open"
    :origin="ui.origin"
    :return-focus="ui.trigger"
    @click.self="ui.close()"
    @closed="ui.settle()"
  >
    <div class="sd-dialog" role="dialog" aria-modal="true" :aria-label="t('settings.title')">
      <div class="sd-head">
        <span class="ttl">{{ t('settings.title') }}</span>
      </div>
      <div class="sd-body">
        <!-- 左侧 tab 导航：名 + 实时摘要（不进 tab 也能一眼总览，抄 MachineSettingsModal 范式）。 -->
        <nav class="sd-nav" :aria-label="t('settings.title')">
          <button
            v-for="s in navItems"
            :key="s.key"
            type="button"
            class="sd-nav-item"
            :class="{ on: activeTab === s.key }"
            :data-tab="s.key"
            :data-testid="`settings-tab-${s.key}`"
            :aria-current="activeTab === s.key ? 'true' : undefined"
            @click="selectTab(s.key)"
          >
            <span class="sd-nav-lbl">{{ s.label }}</span>
            <span class="sd-nav-sum tnum">{{ s.summary }}</span>
          </button>
        </nav>
        <!-- 右侧内容：首次点开才挂载（v-if），此后只切显隐（v-show）——编辑态跨 tab 保留，
             填半张 webhook 表单去看别的 tab 再回来不该白填；同时不为没打开过的面板打请求。 -->
        <div class="sd-pane" :class="{ 'sd-swap': swapped, flush: activeTab === 'apps' || activeTab === 'plugins' || activeTab === 'vault' || activeTab === 'notify' }">
          <section v-if="mountedTabs.has('appearance')" v-show="activeTab === 'appearance'" class="sd-sec">
            <SettingsAppearance />
          </section>
          <!-- compat: T-46 下游自带「派活分档」「守则」时用它的，否则用核心自己的；见过渡台账。 -->
          <section v-if="mountedTabs.has('dispatchPolicy')" v-show="activeTab === 'dispatchPolicy'" class="sd-sec">
            <component :is="pluginSettingsTab('dispatchPolicy')" v-if="pluginSettingsTab('dispatchPolicy')" />
            <SettingsDispatchPolicy v-else :key="reloadKeys.dispatchPolicy ?? 0" @summary="dispatchTierCount = $event" />
          </section>
          <section v-if="mountedTabs.has('rules')" v-show="activeTab === 'rules'" class="sd-sec">
            <component :is="pluginSettingsTab('rules')" v-if="pluginSettingsTab('rules')" />
            <SettingsRules v-else :key="reloadKeys.rules ?? 0" @summary="ruleCount = $event" />
          </section>
          <section v-if="mountedTabs.has('approval')" v-show="activeTab === 'approval'" class="sd-sec">
            <SettingsApproval />
          </section>
          <section v-if="mountedTabs.has('sayHi')" v-show="activeTab === 'sayHi'" class="sd-sec">
            <SettingsSayHi :key="reloadKeys.sayHi ?? 0" @summary="sayHiCount = $event" />
          </section>
          <section v-if="mountedTabs.has('notify') && settingsTabVisible('notify')" v-show="activeTab === 'notify'" class="sd-sec sd-fill">
            <SettingsNotify :key="reloadKeys.notify ?? 0" @count="channelCount = $event" />
          </section>
          <section v-if="mountedTabs.has('agents')" v-show="activeTab === 'agents'" class="sd-sec"><component :is="pluginSettingsTab('agents') ?? AgentAccessView" /></section>
          <!-- 应用 / 插件页签自带固定区与一个滚动体：占满内容区高度（sd-fill），内容区本身不滚、不留内边距（.flush）。 -->
          <section v-if="mountedTabs.has('apps')" v-show="activeTab === 'apps'" class="sd-sec sd-fill">
            <SettingsApps :key="reloadKeys.apps ?? 0" @summary="appSum = $event" @vault-changed="mountedTabs.has('vault') && bump('vault')" />
          </section>
          <section v-if="mountedTabs.has('plugins')" v-show="activeTab === 'plugins'" class="sd-sec sd-fill">
            <SettingsPlugins :key="reloadKeys.plugins ?? 0" @summary="pluginSum = $event" @vault-changed="mountedTabs.has('vault') && bump('vault')" />
          </section>
          <section v-if="mountedTabs.has('vault')" v-show="activeTab === 'vault'" class="sd-sec sd-fill">
            <SettingsVault :key="reloadKeys.vault ?? 0" @summary="vaultSum = $event" @changed="bump('plugins')" />
          </section>
          <section v-if="mountedTabs.has('connections')" v-show="activeTab === 'connections'" class="sd-sec">
            <component :is="SettingsConnections" v-if="SettingsConnections" :key="reloadKeys.connections ?? 0" @count="connectionCount = $event" />
          </section>
          <section v-if="mountedTabs.has('memory')" v-show="activeTab === 'memory'" class="sd-sec">
            <SettingsMemory :key="reloadKeys.memory ?? 0" @summary="memoryContextOn = $event" />
          </section>
          <section v-if="mountedTabs.has('security')" v-show="activeTab === 'security'" class="sd-sec">
            <SettingsSecurity :key="reloadKeys.security ?? 0" @status="hasPin = $event" />
          </section>
          <section v-if="mountedTabs.has('privacy')" v-show="activeTab === 'privacy'" class="sd-sec">
            <SettingsPrivacy />
          </section>
          <section v-if="mountedTabs.has('about')" v-show="activeTab === 'about'" class="sd-sec">
            <SettingsAbout />
          </section>
        </div>
      </div>
      <div class="sd-foot">
        <div ref="footSlot" class="sd-foot-actions" data-testid="settings-foot-actions" />
        <button type="button" class="sd-close" data-testid="settings-close" @click="ui.close()">
          {{ t('common.close') }}
        </button>
      </div>
    </div>
  </DialogMotion>
</template>

<style scoped>
/* 弹窗壳：遮罩 / 居中 / 进出场动效由 DialogMotion 提供，这里只指定层级（z-index:90，与机器设置同层——两者不会同时开）。
   注意 OpPasswordDialog / ConfirmDialog 层级更高（120+），故安全 tab 的 challenge 与删除确认能正常盖在本框之上。 */
.sd-mask {
  z-index: var(--z-dialog);
}
.sd-dialog {
  width: min(1280px, calc(100vw - 32px));
  /* 固定高度（非 max-height）：切 tab 不改变弹窗外形，导航与页脚位置稳定，内容区自滚。 */
  height: min(760px, calc(100dvh - 32px));
  display: flex;
  flex-direction: column;
  overflow: hidden;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 14px;
  box-shadow: 0 12px 40px rgba(0, 0, 0, 0.18);
}
.sd-head {
  display: flex;
  align-items: baseline;
  gap: 10px;
  padding: 16px 22px 12px;
  border-bottom: 1px solid var(--line);
  flex: none;
}
.sd-head .ttl {
  font-size: 15px;
  font-weight: 600;
  color: var(--ink);
}
.sd-body {
  flex: 1;
  display: flex;
  min-height: 0;
}
/* 左导航：tab 名 + 摘要总览。当前 tab 用品牌淡底（语义=所在位置，非唤醒——金只给「需要你」的待办）。 */
.sd-nav {
  width: 190px;
  flex: none;
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding: 10px 8px;
  border-right: 1px solid var(--line);
  overflow-y: auto;
}
.sd-nav-item {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 3px;
  padding: 9px 11px;
  border: 0;
  border-radius: 8px;
  background: transparent;
  font-family: inherit;
  text-align: left;
  cursor: pointer;
}
.sd-nav-item:hover {
  background: var(--paper-3);
}
.sd-nav-item.on {
  background: var(--azure-wash);
}
.sd-nav-lbl {
  font-size: 13px;
  font-weight: 600;
  color: var(--ink-2);
}
.sd-nav-item.on .sd-nav-lbl {
  color: var(--azure-strong);
}
.sd-nav-sum {
  font-size: 12px;
  color: var(--ink-faint);
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.sd-pane {
  flex: 1;
  min-width: 0;
  overflow-y: auto;
  scrollbar-gutter: stable; /* 有滚动条的页和没有的页内容不左右跳（如「MCP / Skills」切页签） */
  padding: 16px 22px 18px;
  background: var(--paper);
}
/* 插件页签：内容区不滚、不留内边距，由插件页自己的固定区与滚动体占满（只有一个滚动体）。 */
.sd-pane.flush {
  overflow: hidden;
  padding: 0;
  scrollbar-gutter: auto;
}
.sd-fill {
  height: 100%;
  min-height: 0;
}
/* 切分页的轻过渡：新显示的那一页淡入并上浮几像素，只用 opacity / transform。 */
.sd-swap .sd-sec {
  /* backwards：只在动画开始前压住起点，结束后不留任何填充，免得留下 transform 成了子层 fixed 的包含块。 */
  animation: sd-sec-in 0.18s cubic-bezier(0.22, 1, 0.36, 1) backwards;
}
@keyframes sd-sec-in {
  from {
    opacity: 0;
    transform: translateY(4px);
  }
}
@media (prefers-reduced-motion: reduce) {
  .sd-swap .sd-sec {
    animation: none;
  }
}
.sd-foot {
  flex: none;
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 10px 22px 14px;
  border-top: 1px solid var(--line);
}
/* 当前 tab 的主操作与其状态文案落在这里：状态靠左、按钮靠右，「关闭」始终在最右。 */
.sd-foot-actions {
  display: flex;
  flex: 1;
  min-width: 0;
  align-items: center;
  justify-content: flex-end;
  gap: 10px;
}
/* 页脚内容由各设置页 Teleport 进来，脱离了原组件的 scoped 祖先选择器。
   壳层必须兜底按钮尺寸，否则主操作会退化成浏览器默认的窄小按钮。 */
.sd-foot-actions :deep(button) {
  box-sizing: border-box;
  flex: none;
  min-height: 34px;
  padding: 6px 14px;
  border: 1px solid var(--line);
  border-radius: 8px;
  background: var(--paper-2);
  color: var(--ink-2);
  cursor: pointer;
  font: inherit;
  font-size: 13px;
  white-space: nowrap;
}
.sd-foot-actions :deep(button:hover:not(:disabled)) {
  border-color: var(--azure);
  color: var(--ink);
}
.sd-foot-actions :deep(button.primary:hover:not(:disabled)) { color: var(--on-accent); }
.sd-foot-actions :deep(button:disabled) {
  cursor: not-allowed;
  opacity: .5;
}
.sd-foot-actions :deep(button.primary) {
  min-width: 132px;
  border-color: var(--azure);
  background: var(--azure);
  color: var(--on-accent);
}
/* 自动问候已有自己的主按钮类；Teleport 后由壳层提高特异性，避免通用兜底把品牌主色盖掉。 */
.sd-foot-actions :deep(button.sh-save) {
  border-color: var(--azure);
  background: var(--azure);
  color: var(--on-accent);
}
/* 关闭是次要动作：主色实心留给当前 tab 的主操作（如「保存」），一行里只保留一个主按钮。 */
.sd-close {
  font: inherit;
  font-size: 13px;
  padding: 6px 16px;
  border-radius: 8px;
  background: var(--paper-2);
  border: 1px solid var(--line);
  color: var(--ink-2);
  cursor: pointer;
}
.sd-close:hover {
  background: var(--paper-3);
  color: var(--ink);
}
/* 窄视口（≤720px）降级：上下结构，导航横排可滚，摘要收起（抄机器设置既有断点范式）。 */
@media (max-width: 720px) {
  .sd-dialog {
    width: calc(100vw - 20px);
    height: calc(100dvh - 20px);
  }
  .sd-body {
    flex-direction: column;
  }
  .sd-nav {
    width: auto;
    flex-direction: row;
    overflow-x: auto;
    overflow-y: hidden;
    border-right: 0;
    border-bottom: 1px solid var(--line);
    padding: 8px;
  }
  .sd-nav-item {
    flex: none;
  }
  .sd-nav-sum {
    display: none;
  }
  .sd-pane:not(.flush) {
    padding: 14px 16px 16px;
  }
}
</style>
