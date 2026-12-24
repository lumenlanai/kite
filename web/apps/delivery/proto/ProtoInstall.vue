<script setup lang="ts">
// 设置 · 插件里安装「产品交付」：预览 → 安装中 → 装到一半停下。外框照设置弹框与插件添加流程的尺寸和样式画，
// 中间「会用到」那张清单（pi-*）是要沿用的部分。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { KToast, toast } from '../../../packages/kite-app-ui/src'
import icon from '../icons/delivery.svg'
import { locale } from '../i18n'
import ProtoGrants, { type Grants } from './ProtoGrants.vue'
import type { InstallPhase } from './scenes'

const props = defineProps<{ phase: InstallPhase; still?: boolean }>()
const emit = defineEmits<{ close: []; installed: [grants: Grants] }>()
const grants = ref<Grants>({})
const left = computed(() => 2 - Object.keys(grants.value).length)
type State = 'will' | 'running' | 'done' | 'failed' | 'waiting' | 'ready'
const L = {
  zh: {
    settings: '设置', plugins: '插件', name: '产品交付', title: '安装「产品交付」', desc: '从里程碑到发布，看清每一步走到哪里', official: '官方插件 1.0.0', uses: '会用到', decide: '要你决定', left: (n: number) => `还有 ${n} 项没选`, optional: '可选', app: '应用',
    robin: '知更', robinFor: '读写里程碑', flicker: '巡枝', flickerFor: '验收方案与结论', githubFor: '查看候选版本', self: '产品交付', selfFor: '从里程碑到发布的进度',
    will: '将安装', running: '安装中', done: '已安装', failed: '没装上', waiting: '等待安装', ready: '已就绪', cost: '花费和删除仍会逐次问你', install: '安装 3 项', busy: '安装中', resume: '继续安装', close: '关闭', back: '返回',
    stopped: '已安装 1 项，巡枝没装上。继续安装会从这里开始', nav: ['外观', '派活', '规则', '审批', '通知', '插件', '保险箱', '记忆', '安全', '关于'],
  },
  en: {
    settings: 'Settings', plugins: 'Plugins', name: 'Product Delivery', title: 'Install Product Delivery', desc: 'See where every step stands, from milestone to release', official: 'Official plugin 1.0.0', uses: 'Uses', decide: 'For you to decide', left: (n: number) => `${n} left to choose`, optional: 'Optional', app: 'App',
    robin: 'Robin', robinFor: 'Read and write milestones', flicker: 'Flicker', flickerFor: 'Acceptance plans and results', githubFor: 'See candidates', self: 'Product Delivery', selfFor: 'Progress from milestone to release',
    will: 'Will install', running: 'Installing', done: 'Installed', failed: 'Didn’t install', waiting: 'Waiting', ready: 'Ready', cost: 'You’ll still be asked before anything costs money or gets deleted', install: 'Install 3', busy: 'Installing', resume: 'Continue', close: 'Close', back: 'Back',
    stopped: '1 installed. Flicker didn’t install. Continue to pick up from here', nav: ['Appearance', 'Dispatch', 'Rules', 'Approvals', 'Notifications', 'Plugins', 'Vault', 'Memory', 'Security', 'About'],
  },
}
const s = computed(() => L[locale.value])
const states = ref<State[]>(['will', 'will', 'ready', 'will'])
const running = computed(() => states.value.includes('running'))
const stopped = computed(() => states.value.includes('failed'))
const rows = computed(() => [
  { key: 'robin', name: s.value.robin, use: s.value.robinFor, tag: '' },
  { key: 'flicker', name: s.value.flicker, use: s.value.flickerFor, tag: '' },
  { key: 'github', name: 'GitHub', use: s.value.githubFor, tag: s.value.optional },
  { key: 'self', name: s.value.self, use: s.value.selfFor, tag: s.value.app },
].map((r, i) => ({ ...r, state: states.value[i] })))
const CLS: Record<State, string> = { will: '', waiting: '', running: 'az', done: 'ok', ready: 'ok', failed: 'bad' }

let timers: ReturnType<typeof setTimeout>[] = []
const clear = () => { timers.forEach(clearTimeout); timers = [] }
const later = (ms: number, run: () => void) => timers.push(setTimeout(run, ms))
const stop = () => { states.value = ['done', 'failed', 'ready', 'waiting']; toast(s.value.stopped, { tone: 'bad', duration: 6000 }) }
function start() {
  clear()
  if (stopped.value) {
    states.value = ['done', 'running', 'ready', 'waiting']
    later(1200, () => { states.value = ['done', 'done', 'ready', 'running'] })
    later(2400, () => { states.value = ['done', 'done', 'ready', 'done'] })
    later(3200, () => emit('installed', grants.value))
    return
  }
  states.value = ['running', 'waiting', 'ready', 'waiting']
  later(1200, () => { states.value = ['done', 'running', 'ready', 'waiting'] })
  later(2600, stop)
}
watch(() => props.phase, (p) => {
  clear()
  grants.value = p === 'preview' ? {} : { sessions: true, files: true }
  if (p === 'installing') states.value = ['done', 'running', 'ready', 'waiting']
  else if (p === 'stopped') stop()
  else states.value = ['will', 'will', 'ready', 'will']
}, { immediate: true })
onBeforeUnmount(clear)
</script>

<template>
  <div class="pi-mask">
    <div class="pi-dialog" role="dialog" aria-modal="true" :aria-label="s.settings" data-testid="install-dialog">
      <div class="pi-head">{{ s.settings }}</div>
      <div class="pi-body">
        <nav class="pi-nav" :aria-label="s.settings"><span v-for="n in s.nav" :key="n" :class="{ on: n === s.plugins }">{{ n }}</span></nav>
        <div class="pi-pane">
          <p class="pi-crumb">{{ s.plugins }}<span>/</span><b>{{ s.name }}</b></p>
          <header class="pi-title">
            <button type="button" :title="s.back" :aria-label="s.back" @click="emit('close')"><i class="wb-ico" style="--src: url(/icons/wb/chev-left.svg)" aria-hidden="true"></i></button>
            <h3>{{ s.title }}</h3>
          </header>
          <div class="pi-about">
            <span class="pi-icon"><img :src="icon" alt="" /></span>
            <div><b>{{ s.desc }}</b><small><i class="wb-ico" style="--src: url(/icons/wb/shield.svg)" aria-hidden="true"></i>{{ s.official }}</small></div>
          </div>
          <p class="wb-sec">{{ s.uses }}</p>
          <ul class="wb-card pi-list" data-testid="install-list">
            <li v-for="r in rows" :key="r.key" :data-state="r.state" data-testid="install-row">
              <b>{{ r.name }}</b><span v-if="r.tag" class="wb-tag">{{ r.tag }}</span><small>{{ r.use }}</small>
              <span class="wb-tag pi-state" :class="CLS[r.state]" role="status">{{ s[r.state] }}</span>
            </li>
          </ul>
          <p class="wb-sec">{{ s.decide }}</p>
          <ProtoGrants class="wb-card" :value="grants" :disabled="running" @set="(k, on) => (grants = { ...grants, [k]: on })" />
          <p class="pi-cost">{{ s.cost }}</p>
        </div>
      </div>
      <div class="pi-foot">
        <span class="pi-left" role="status" data-testid="install-left">{{ left ? s.left(left) : '' }}</span>
        <button type="button" class="wb-btn primary pi-go" :disabled="running || !!left" data-testid="install-go" @click="start">{{ running ? s.busy : stopped ? s.resume : s.install }}</button>
        <button type="button" class="wb-btn" @click="emit('close')">{{ s.close }}</button>
      </div>
    </div>
    <KToast />
  </div>
</template>

<style scoped>
.pi-mask { position: fixed; inset: 0; z-index: 90; display: grid; place-items: center; background: rgba(24, 34, 46, .32); color: var(--ink); }
.pi-dialog { display: flex; flex-direction: column; width: min(1280px, calc(100vw - 32px)); height: min(760px, calc(100dvh - 88px)); overflow: hidden; border: 1px solid var(--line); border-radius: 14px; background: var(--paper-2); box-shadow: 0 12px 40px rgba(0, 0, 0, .18); }
.pi-head { flex: none; padding: 16px 22px 12px; border-bottom: 1px solid var(--line); font-size: 15px; font-weight: 600; }
.pi-body { flex: 1; display: flex; min-height: 0; }
.pi-nav { display: flex; flex-direction: column; gap: 2px; flex: none; width: 190px; padding: 10px 8px; overflow-y: auto; border-right: 1px solid var(--line); }
.pi-nav span { padding: 10px 11px; border-radius: 8px; color: var(--ink-2); font-size: 13px; font-weight: 600; }
.pi-nav .on { background: var(--azure-wash); color: var(--azure-strong); }
.pi-pane { flex: 1; min-width: 0; padding: 14px 22px 20px; overflow-y: auto; background: var(--paper); }
.pi-crumb { display: flex; gap: 8px; margin: 0; color: var(--ink-2); font-size: 13px; line-height: 28px; }
.pi-crumb b { color: var(--ink); font-weight: 400; }
.pi-title { display: flex; align-items: center; gap: 8px; padding: 10px 0 12px; border-bottom: 1px solid var(--line-2); }
.pi-title button { display: grid; place-items: center; width: 28px; height: 28px; margin-left: -6px; padding: 0; border: 0; border-radius: 8px; background: none; color: var(--ink-2); cursor: pointer; }
.pi-title button:hover { background: var(--paper-3); }
.pi-title .wb-ico { width: 18px; height: 18px; }
.pi-title h3 { margin: 0; font-size: 15px; font-weight: 600; }
.pi-about { display: flex; align-items: center; gap: 12px; padding-top: 16px; }
.pi-icon { display: grid; place-items: center; flex: none; width: 44px; height: 44px; border: 1px solid var(--line); border-radius: 12px; background: var(--icon-plate); }
.pi-icon img { width: 30px; height: 30px; }
.pi-about b, .pi-about small { display: block; }
.pi-about b { font-size: 14px; }
.pi-about small { margin-top: 2px; color: var(--ink-2); font-size: 12.5px; }
.pi-about .wb-ico { width: 13px; height: 13px; margin-right: 4px; color: var(--teal-ink); vertical-align: -2px; }
.pi-list { margin: 0; padding: 0; list-style: none; }
.pi-list li { display: flex; align-items: center; gap: 8px; height: 52px; padding: 0 16px; font-size: 13px; }
.pi-list li + li { border-top: 1px solid var(--line-2); }
.pi-list b { flex: none; min-width: 64px; font-weight: 600; }
.pi-list small { flex: 1 1 auto; min-width: 0; overflow: hidden; color: var(--ink-2); font-size: 12.5px; text-overflow: ellipsis; white-space: nowrap; }
.pi-state { flex: none; justify-content: center; width: 92px; }
.pi-cost { margin: 12px 0 0; color: var(--ink-2); font-size: 12.5px; }
.pi-foot { flex: none; display: flex; justify-content: flex-end; gap: 10px; padding: 10px 22px 14px; border-top: 1px solid var(--line); }
.pi-foot .wb-btn { justify-content: center; min-height: 34px; padding: 6px 16px; font-size: 13px; }
.pi-left { align-self: center; margin-right: auto; color: var(--ink-2); font-size: 13px; }
.pi-go { min-width: 132px; }
@media (max-width: 680px) { .pi-nav { display: none; } .pi-pane { padding-inline: 16px; } .pi-list li { padding: 0 12px; } .pi-foot { flex-wrap: wrap; padding-inline: 16px; } .pi-left { flex: 1 0 100%; height: 20px; } }
</style>
