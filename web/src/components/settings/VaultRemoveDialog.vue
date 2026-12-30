<script setup lang="ts">
// 删除一份密钥 / 断开一个账号 / 停用智能体的密钥：先写清会影响谁，再由本人点。
import { computed, ref } from 'vue'
import { fetchKeySupport, stopAgentKey } from '../../api/agentKey'
import SettingsDialogShell from './SettingsDialogShell.vue'
import PhraseText from '../PhraseText.vue'
import { pluginsApi } from '../../api/plugins'
import { VaultError, vaultApi } from '../../api/vault'
import type { VaultItem } from '../../wire/vault'
import { toast, toastError, toastSuccess } from '../../composables/useToast'
import { t, tn } from '../../i18n'
import { newKey } from '../../util/idempotencyKey'
import { siteText } from '../plugins/pluginText'

const props = defineProps<{ item: VaultItem }>()
const emit = defineEmits<{ close: []; removed: [] }>()
const busy = ref(false)
// 确认之前用它的插件变了：换成服务端带回的最新几个，再由本人点一次。
const uses = ref(props.item.usedBy)
/** 断开的说法里要用到插件名与对方网站名。 */
const plugin = computed(() => { const name = uses.value[0]?.name ?? props.item.name; return { name, displayName: { zh: name, en: name }, permissions: { connectSite: props.item.site } } })
const words = computed(() => {
  const x = props.item
  if (x.kind === 'agent_key') return { title: t('vault.stop.title'), text: t('vault.stop.text'), go: t('vault.act.stop'), done: t('vault.toast.stopped') }
  if (x.kind === 'login') {
    return { title: siteText('vault.off.title', plugin.value), text: siteText('vault.off.text', plugin.value), go: t('vault.act.disconnect'), done: '' }
  }
  return { title: t('vault.del.title', { name: x.name }), text: uses.value.length ? tn('vault.del.uses', uses.value.length) : t('vault.del.none'), go: t('vault.act.delete'), done: t('vault.toast.deleted', { name: x.name }) }
})
const listed = computed(() => props.item.kind === 'secret' || props.item.kind === 'plugin_secret')
async function go() {
  if (busy.value) return
  busy.value = true
  const done = words.value.done
  try {
    if (props.item.kind === 'login') await disconnect()
    else {
      if (props.item.kind === 'agent_key') await stopKey()
      else await vaultApi.remove(props.item.id, uses.value.length)
      toastSuccess(done)
    }
    emit('removed')
  } catch (e) {
    if (e instanceof VaultError && e.usedBy) uses.value = e.usedBy
    toastError(t('plugins.toast.failed'))
  } finally { busy.value = false }
}
/** 断开走连接自己的接口：对方网站那边有没有一并取消，照实说。 */
async function disconnect() {
  const id = uses.value[0]?.installId
  if (!id) throw new Error('no plugin')
  const { remoteRevoked } = await pluginsApi.disconnect(id)
  if (remoteRevoked === 'done') toastSuccess(siteText('plugins.toast.disconnected', plugin.value))
  else toast(siteText(remoteRevoked === 'kept' ? 'plugins.toast.disconnectedKept' : 'plugins.toast.disconnectedLeft', plugin.value), 6000)
}
/** 智能体的密钥走它现有的停用接口。 */
async function stopKey() {
  const now = await fetchKeySupport()
  const bindingId = now.agentKey?.account.keyVersion?.bindingId ?? now.binding.bindingId
  if (bindingId) await stopAgentKey({ bindingId }, newKey())
}
</script>

<template>
  <SettingsDialogShell :title="words.title" :busy="busy" testid="vault-remove-dialog" @close="busy || emit('close')">
    <p class="rds-note"><PhraseText :text="words.text" /></p>
    <ul v-if="listed && uses.length" class="vrd-uses" data-testid="vault-remove-uses"><li v-for="(u, i) in uses" :key="i">{{ u.name }}</li></ul>
    <p v-if="listed" class="rds-note"><PhraseText :text="t('vault.del.note')" /></p>
    <template #foot>
      <button type="button" class="wb-btn" :disabled="busy" @click="emit('close')">{{ t('common.cancel') }}</button>
      <button type="button" class="wb-btn vrd-go" :disabled="busy" data-testid="vault-remove-go" @click="go">{{ words.go }}</button>
    </template>
  </SettingsDialogShell>
</template>

<style scoped>
.vrd-uses { margin: 0; padding: 4px 14px; border: 1px solid var(--line); border-radius: 10px; list-style: none; font-size: 13px; }
.vrd-uses li { padding: 7px 0; }
.vrd-uses li + li { border-top: 1px solid var(--line-2); }
.vrd-go, .vrd-go:hover:not(:disabled) { border-color: var(--vermilion); background: var(--vermilion); color: var(--on-accent); font-weight: 600; }
</style>
