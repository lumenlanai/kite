<script setup lang="ts">
// 应用要的权限，逐项「不允许 / 允许」，还没选的两边都不选中；下面写清看到的内容可能去哪。
// 安装确认、插件详情、权限弹框、「等你决定」的权限卡用的是同一块。没有「全部允许」。
import { computed } from 'vue'
import { t } from '../../i18n'
import { lt, opsList } from '../../util/opsFormat'
import type { PluginAppPermission, PluginPermissionChoices, PluginReach } from '../../wire/plugins'
import { PERMISSION_NEEDS, withChoice } from './appPermissions'

type Choices = PluginPermissionChoices['choices']
const props = defineProps<{ items: PluginAppPermission[]; reach?: PluginReach[]; disabled?: boolean }>()
const choices = defineModel<Choices>({ required: true })
const sent = computed(() => {
  const all = props.reach ?? []
  return opsList([...all.flatMap((r) => (r.kind === 'host' && r.host ? [r.host] : [])), ...(all.some((r) => r.kind === 'program') ? [t('apps.perm.program')] : [])])
})
const written = computed(() => opsList((props.reach ?? []).flatMap((r) => (r.kind === 'plugin' ? [lt(r.name)] : []))))
/** 靠另一项的，那一项没允许时不能允许。 */
const locked = (id: PluginAppPermission['id'], v: 'allow' | 'deny') => {
  const need = PERMISSION_NEEDS[id]
  return v === 'allow' && !!need && choices.value[need] !== 'allow'
}
const note = (x: PluginAppPermission) => (!choices.value[x.id] ? t('apps.perm.undecided') : x.fromUpgrade ? t('apps.perm.fromUpgrade') : '')
function pick(id: PluginAppPermission['id'], v: 'allow' | 'deny') {
  if (!props.disabled && choices.value[id] !== v) choices.value = withChoice(props.items, choices.value, id, v)
}
</script>

<template>
  <div class="apc" data-testid="app-permissions">
    <ul class="wb-card apc-rows">
      <li v-for="x in items" :key="x.id" class="apc-row" :data-testid="`app-permission-${x.id}`">
        <span class="apc-l"><b>{{ lt(x.name) }}</b><small>{{ lt(x.detail) }}</small></span>
        <span class="apc-r">
          <span class="apc-seg" role="radiogroup" :aria-label="lt(x.name)">
            <button
              v-for="v in (['deny', 'allow'] as const)" :key="v" type="button" role="radio" class="apc-opt" :class="{ on: choices[x.id] === v }"
              :aria-checked="choices[x.id] === v" :disabled="disabled || locked(x.id, v)" :data-v="v" @click="pick(x.id, v)"
            >{{ v === 'allow' ? t('apps.perm.allow') : t('apps.perm.deny') }}</button>
          </span>
          <small class="apc-un">{{ note(x) }}</small>
        </span>
      </li>
    </ul>
    <p v-if="sent" class="apc-reach" data-testid="app-reach-sent">{{ t('apps.perm.sent', { list: sent }) }}</p>
    <p v-if="written" class="apc-reach" data-testid="app-reach-written">{{ t('apps.perm.written', { list: written }) }}</p>
  </div>
</template>

<style scoped>
.apc { display: flex; flex-direction: column; gap: 6px; container-type: inline-size; }
.apc-rows { margin: 0; padding: 0; list-style: none; background: var(--paper); }
.apc-row { display: grid; grid-template-columns: minmax(0, 1fr) auto; align-items: center; gap: 12px; padding: 10px 14px; border-top: 1px solid var(--line-2); }
.apc-row:first-child { border-top: 0; }
.apc-l { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
.apc-l b { color: var(--ink); font-size: 13px; font-weight: 600; }
.apc-l small { color: var(--ink-2); font-size: 12px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.apc-r { display: flex; flex-direction: column; align-items: flex-end; gap: 2px; }
.apc-seg { display: inline-flex; padding: 2px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper-2); }
.apc-opt { display: inline-grid; height: 28px; padding: 0 12px; place-items: center; border: 0; border-radius: 7px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; white-space: nowrap; cursor: pointer; }
.apc-opt:hover:not(:disabled):not(.on) { color: var(--ink); }
.apc-opt:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.apc-opt.on { background: var(--paper); color: var(--ink); box-shadow: 0 0 0 1px var(--azure); }
.apc-opt:disabled { cursor: default; }
.apc-opt:disabled:not(.on) { opacity: .45; }
.apc-un { height: 1.5em; color: var(--ink-faint); font-size: 11.5px; line-height: 1.5; white-space: nowrap; }
.apc-reach { margin: 0 2px; color: var(--ink-2); font-size: 12px; line-height: 1.6; overflow-wrap: anywhere; }
@container (max-width: 420px) {
  .apc-row { grid-template-columns: 1fr; gap: 6px; padding-inline: 12px; }
  .apc-r { flex-direction: row; align-items: center; gap: 6px; }
}
</style>
