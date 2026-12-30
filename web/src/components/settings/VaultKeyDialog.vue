<script setup lang="ts">
// 存一份密钥 / 更换密钥：外框与录入和连接账号页是同一套（VaultBlock + VaultFields），这里只管选哪一种、存到哪一份。
import { computed, ref } from 'vue'
import SettingsDialogShell from './SettingsDialogShell.vue'
import VaultBlock from '../vault/VaultBlock.vue'
import VaultFields from '../vault/VaultFields.vue'
import KSelect from '../ui/KSelect.vue'
import PhraseText from '../PhraseText.vue'
import { VaultError, vaultApi } from '../../api/vault'
import type { VaultItem, VaultType } from '../../wire/vault'
import { tight } from '../plugins/pluginText'
import { toastError, toastSuccess } from '../../composables/useToast'
import { t, tn } from '../../i18n'
import { lt } from '../../util/opsFormat'

const props = defineProps<{ item?: VaultItem; types: VaultType[] }>()
const emit = defineEmits<{ close: []; /** 这一份在别处被换过：请外面重读后再试。 */ stale: []; saved: [renamed?: { from: string; to: string }] }>()
const typeKey = ref(props.types[0]?.key ?? '')
const type = computed(() => props.types.find((x) => x.key === typeKey.value))
const fields = computed(() => props.item?.fields ?? type.value?.fields ?? [])
const suggested = computed(() => (props.item || !type.value ? undefined : tight(t('plugins.connect.newName', { site: lt(type.value.site), type: lt(type.value.type) }))))
const entry = ref<InstanceType<typeof VaultFields> | null>(null)
const busy = ref(false)
const note = computed(() => {
  const x = props.item
  if (!x) return t('vault.new.note')
  if (x.kind === 'plugin_secret') return t('vault.replace.noteOnly', { name: x.usedBy[0]?.name ?? x.name })
  return x.usedBy.length ? tn('vault.replace.note', x.usedBy.length) : t('vault.replace.note0')
})
async function save() {
  if (!entry.value?.ready || busy.value) return
  busy.value = true
  const v = entry.value.value()
  try {
    let renamed: { from: string; to: string } | undefined
    if (props.item) renamed = { from: props.item.id, to: (await vaultApi.replace(props.item.id, { fields: v.fields, expiresOn: v.expiresOn, generation: props.item.generation })).id }
    else await vaultApi.create({ typeKey: typeKey.value, ...v })
    entry.value?.clear()
    emit('saved', renamed)
    toastSuccess(t(!props.item ? 'vault.toast.saved' : 'vault.toast.replaced'))
  } catch (e) {
    const code = e instanceof VaultError ? e.code : ''
    if (code === 'connect_credential_rejected') entry.value?.reject(t('vault.err.rejected'))
    else if (code === 'webhook_invalid_host') entry.value?.reject(t('vault.err.webhookHost'))
    // 插件更新后密钥要送去的地方变了：在这里再试没有用，要去重新连接。
    else if (code === 'mcp_binding_expired' && props.item) toastError(t('vault.err.moved'))
    else if (code === 'mcp_endpoint_unreachable' && props.item) toastError(tight(t('vault.err.offline', { site: lt(props.item.site) })))
    else {
      if (code === 'conflict') emit('stale')
      toastError(t('vault.err.save'))
    }
  } finally { busy.value = false }
}
</script>

<template>
  <SettingsDialogShell :title="item ? t('vault.replace.title', { name: item.name }) : t('vault.new.title')" :busy="busy" testid="vault-key-dialog" @close="busy || emit('close')">
    <p class="rds-note"><PhraseText :text="note" /></p>
    <div v-if="!item" class="rds-f"><span>{{ t('vault.new.which') }}</span>
      <KSelect :model-value="typeKey" :options="types.map((x) => ({ value: x.key, label: `${lt(x.site)} · ${lt(x.type)}` }))" :label="t('vault.new.which')" testid="vault-type" @update:model-value="typeKey = $event as string" />
    </div>
    <VaultBlock :title="t('vault.nav')" :note="t(!item ? 'vault.block.whenNew' : item.checked ? 'vault.block.whenReplace' : 'vault.block.whenReplaceUnchecked')">
      <VaultFields ref="entry" :fields="fields" :suggested="suggested" :disabled="busy" focus @submit="save" />
    </VaultBlock>
    <template #foot>
      <button type="button" class="wb-btn" :disabled="busy" @click="emit('close')">{{ t('common.cancel') }}</button>
      <button type="button" class="wb-btn primary" :disabled="busy || !entry?.ready" data-testid="vault-save" @click="save">{{ t('vault.save') }}</button>
    </template>
  </SettingsDialogShell>
</template>
