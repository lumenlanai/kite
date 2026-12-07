<script setup lang="ts">
// 权限决策卡：智能体想在某台云服务器上执行命令，等你答复（「每次问我」档）。
// 这是对一次请求的答复，不是在几类东西里选一个，所以不走 ChoiceCards。答一次只生效一次，卡片 30 分钟没人答自动取消。
import { computed } from 'vue'
import { t } from '../../i18n'

// action：command（默认，缺省也按它）/ set_mode / convert / rescue / trust_host_key；detail：convert 时是 to_host 或 to_server，
// trust_host_key 时是「算法 指纹」。
// 非命令动作只问「这一次」，标题下给一行说明，不画「命令」「目录」，也没有「允许 30 分钟」。
const props = defineProps<{ name: string; session: string; command: string; cwd?: string; action?: string; detail?: string; covered?: boolean; busy?: boolean }>()
const emit = defineEmits<{ answer: [choice: 'allow30' | 'allowOnce' | 'reject' | 'trust'] }>()
const kind = computed<'' | 'setMode' | 'toHost' | 'toServer' | 'rescue' | 'trustHostKey'>(() => {
  if (props.action === 'trust_host_key') return 'trustHostKey'
  if (props.action === 'set_mode') return 'setMode'
  if (props.action === 'convert') return props.detail === 'to_server' ? 'toServer' : 'toHost'
  if (props.action === 'rescue') return 'rescue'
  return ''
})
// 服务器身份：detail 是「算法 指纹」，拆开填进正文。
const hostKey = computed(() => {
  const [algorithm = '', fingerprint = ''] = (props.detail ?? '').split(' ')
  return { algorithm, fingerprint }
})
</script>

<template>
  <article class="sac-card" data-testid="server-access-card">
    <h4 class="sac-h">{{ kind ? t(`srv.card.${kind}.title`, { name }) : t('srv.card.title', { name }) }}</h4>
    <p v-if="kind === 'trustHostKey'" class="sac-body" data-testid="server-access-body">{{ t('srv.card.trustHostKey.body', { name, algorithm: hostKey.algorithm, fingerprint: hostKey.fingerprint }) }}</p>
    <p v-else-if="kind" class="sac-body" data-testid="server-access-body">{{ t(`srv.card.${kind}.body`) }}</p>
    <dl class="sac-kv">
      <dt>{{ t('srv.card.session') }}</dt><dd>{{ session }}</dd>
      <template v-if="!kind && cwd"><dt>{{ t('srv.card.cwd') }}</dt><dd class="sac-cmd" data-testid="server-access-cwd">{{ cwd }}</dd></template>
      <template v-if="!kind"><dt>{{ t('srv.card.command') }}</dt><dd class="sac-cmd">{{ command }}</dd></template>
    </dl>
    <p v-if="covered" class="sac-note" data-testid="server-access-covered">{{ t('srv.card.covered') }}</p>
    <div v-else class="sac-acts">
      <button v-if="!kind" type="button" class="wb-btn primary" :disabled="busy" data-testid="server-access-allow30" @click="emit('answer', 'allow30')">{{ t('srv.card.allow30') }}</button>
      <button v-if="kind === 'trustHostKey'" type="button" class="wb-btn primary" :disabled="busy" data-testid="server-access-trust" @click="emit('answer', 'trust')">{{ t('srv.card.trust') }}</button>
      <button v-else type="button" class="wb-btn" :class="{ primary: kind }" :disabled="busy" data-testid="server-access-once" @click="emit('answer', 'allowOnce')">{{ t('srv.card.allowOnce') }}</button>
      <button type="button" class="wb-btn" :disabled="busy" data-testid="server-access-reject" @click="emit('answer', 'reject')">{{ t('srv.card.reject') }}</button>
    </div>
    <p v-if="!covered" class="sac-note">{{ t('srv.card.expiry') }}</p>
  </article>
</template>

<style scoped>
.sac-card { display: flex; flex-direction: column; gap: 10px; min-width: 0; padding: 14px 16px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); }
.sac-h { margin: 0; font-size: 14px; font-weight: 600; overflow-wrap: anywhere; }
.sac-body { margin: 0; font-size: 12.5px; color: var(--ink-faint); overflow-wrap: anywhere; }
.sac-kv { display: grid; grid-template-columns: max-content minmax(0, 1fr); gap: 4px 10px; margin: 0; font-size: 12.5px; }
.sac-kv dt { color: var(--ink-faint); }
.sac-kv dd { margin: 0; overflow-wrap: anywhere; }
.sac-cmd { font-family: var(--mono); color: var(--cmd-ink); }
.sac-acts { display: flex; flex-wrap: wrap; gap: 8px; }
.sac-acts .wb-btn { min-height: 40px; justify-content: center; }
.sac-note { margin: 0; font-size: 12px; color: var(--ink-faint); }
</style>
