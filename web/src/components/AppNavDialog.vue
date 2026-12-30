<script setup lang="ts">
// 「调整顶栏」弹框：每个应用一行——上移 / 下移、是否显示在顶栏、设为首页（单选，含「默认首页」）。
// 弹框里改的是草稿，点「保存」才写回账号（与智能体同一份）；保存结果用浮层提示，不往页面里插条幅。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { t } from '../i18n'
import { useAppsStore } from '../stores/apps'
import { useUiModeStore } from '../stores/uiMode'
import PluginTile from './plugins/PluginTile.vue'

const emit = defineEmits<{ close: [] }>()
const apps = useAppsStore()
const ui = useUiModeStore()
// 停用的应用不在顶栏上，也就不在这里排。
const usable = computed(() => apps.ordered.filter((a) => a.state !== 'disabled' && a.state !== 'revoked'))
const order = ref<string[]>([])
const shown = ref<string[]>([])
const home = ref('')
const initialized = ref(false)
const rows = computed(() => order.value.map((n) => usable.value.find((a) => a.name === n)).filter((a): a is NonNullable<typeof a> => !!a))
const byAgent = computed(() => ui.setBy === 'agent' && !!ui.appNav)
const busy = ref(false)

/** 首屏直接点「调整顶栏」时 appsStore 可能还没读过：读到了再按当前应用初始化一次草稿；
 *  没读到不初始化也不让保存，免得拿空表把首页设置清掉。 */
function init() {
  if (initialized.value || !apps.known) return
  order.value = usable.value.map((a) => a.name)
  shown.value = usable.value.filter((a) => apps.isShown(a)).map((a) => a.name)
  home.value = apps.homeApp?.name ?? ''
  initialized.value = true
}

function move(i: number, d: -1 | 1) {
  const j = i + d
  if (j < 0 || j >= order.value.length) return
  const next = [...order.value]
  ;[next[i], next[j]] = [next[j], next[i]]
  order.value = next
}
function toggleShow(name: string) {
  shown.value = shown.value.includes(name) ? shown.value.filter((x) => x !== name) : [...shown.value, name]
  if (!shown.value.includes(name) && home.value === name) home.value = ''
}
async function save() {
  if (busy.value || !initialized.value) return
  busy.value = true
  // 停用的应用保持原有的偏好项，不被这次保存清掉。
  const keep = (list: string[]) => list.filter((n) => !usable.value.some((a) => a.name === n))
  const prefs = apps.prefs
  const ok = await apps.saveNav({
    order: [...order.value, ...keep(prefs.order)],
    hidden: [...order.value.filter((n) => !shown.value.includes(n)), ...keep(prefs.hidden)],
    home: home.value,
  })
  busy.value = false
  if (ok) emit('close')
}
const onKey = (e: KeyboardEvent) => { if (e.key === 'Escape') emit('close') }
watch(usable, init)
watch(() => apps.known, init)
onMounted(() => {
  window.addEventListener('keydown', onKey)
  if (!apps.known) void apps.load(true).then(init)
  else init()
})
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
</script>

<template>
  <Teleport to="body">
    <div class="and-mask" data-testid="app-nav-dialog" @click.self="emit('close')">
      <div class="and-box" role="dialog" aria-modal="true" :aria-label="t('apps.nav.title')">
        <h2 class="and-title">{{ t('apps.nav.title') }}</h2>
        <p class="and-lead">{{ t('apps.nav.lead') }}</p>
        <p v-if="byAgent" class="and-agent" data-testid="app-nav-by-agent">{{ t('apps.nav.byAgent') }}</p>
        <p v-if="!rows.length" class="and-empty">{{ t(apps.loaded && !initialized ? 'apps.nav.loadFailed' : 'apps.nav.empty') }}</p>
        <ul v-else class="and-list">
          <li v-for="(a, i) in rows" :key="a.name" class="and-row" :data-testid="`app-nav-row-${a.name}`">
            <span class="and-move">
              <button type="button" :disabled="i === 0" :aria-label="t('apps.nav.up')" @click="move(i, -1)">▲</button>
              <button type="button" :disabled="i === rows.length - 1" :aria-label="t('apps.nav.down')" @click="move(i, 1)">▼</button>
            </span>
            <PluginTile :name="a.title" :size="28" :icon-sha256="a.plugin.iconSha256" />
            <span class="and-name"><b>{{ a.title }}</b></span>
            <label class="and-chk"><input type="checkbox" :checked="shown.includes(a.name)" @change="toggleShow(a.name)" />{{ t('apps.nav.show') }}</label>
            <label class="and-home"><input v-model="home" type="radio" name="and-home" :value="a.name" :disabled="!shown.includes(a.name)" />{{ t('apps.nav.home') }}</label>
          </li>
        </ul>
        <label class="and-default"><input v-model="home" type="radio" name="and-home" value="" />{{ t('apps.nav.homeDefault') }}</label>
        <div class="and-acts">
          <button type="button" class="wb-btn" @click="emit('close')">{{ t('common.cancel') }}</button>
          <button type="button" class="wb-btn primary" :disabled="busy || !initialized" data-testid="app-nav-save" @click="save">{{ t('common.save') }}</button>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.and-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.and-box { width: min(560px, 94vw); max-height: calc(100vh - 40px); overflow-y: auto; padding: 22px 24px; border: 1px solid var(--line); border-radius: 14px; background: var(--paper-2); box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.and-title { margin: 0; color: var(--ink); font-size: 16px; font-weight: 600; }
.and-lead { margin: 8px 0 14px; color: var(--ink-2); font-size: 13px; line-height: 1.65; line-break: strict; text-wrap: pretty; }
.and-agent { margin: -6px 0 12px; color: var(--ink-faint); font-size: 12px; }
.and-empty { margin: 0; padding: 16px; border: 1px dashed var(--line); border-radius: 10px; color: var(--ink-2); font-size: 12.5px; text-align: center; }
.and-list { margin: 0; padding: 0; list-style: none; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); }
.and-row { display: grid; grid-template-columns: auto auto minmax(0, 1fr) auto auto; align-items: center; gap: 10px; min-height: 52px; padding: 6px 12px; border-top: 1px solid var(--line-2); font-size: 13px; color: var(--ink); }
.and-row:first-child { border-top: 0; }
.and-move { display: inline-flex; flex-direction: column; gap: 1px; }
.and-move button { width: 22px; height: 15px; padding: 0; border: 0; border-radius: 4px; background: none; color: var(--ink-2); font-size: 8px; line-height: 1; cursor: pointer; }
.and-move button:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.and-move button:disabled { opacity: .3; cursor: default; }
.and-name { display: flex; min-width: 0; }
.and-name b { font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.and-chk, .and-home, .and-default { display: inline-flex; align-items: center; gap: 6px; color: var(--ink-2); font-size: 12.5px; white-space: nowrap; cursor: pointer; }
.and-default { margin: 12px 0 0 12px; }
.and-acts { display: flex; justify-content: flex-end; gap: 8px; margin-top: 18px; }
.wb-btn.primary { border-color: var(--azure); background: var(--azure); color: #fff; }
</style>
