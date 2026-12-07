<script setup lang="ts">
// 服务器身份弹框：第一次连接 / 和创建时填写的不一致 / 身份变了。有管理权的人可以信任（或接受新身份），其他人只有「知道了」。
// 提交的值就是这次握手看到的（算法, 指纹），服务端要求它仍等于待确认的那一份，对不上就不会生效。
import { computed, ref } from 'vue'
import { t } from '../../i18n'
import { sshErrorText, SSHServerError, trustSSHHostKey } from '../../api/sshServers'
import type { SSHHostKeyFacts } from '../../wire/events'
import type { SSHServerView } from '../../wire/sshServers'
import ServerDialogShell from './ServerDialogShell.vue'

const props = defineProps<{ server: SSHServerView; facts: SSHHostKeyFacts; changed: boolean }>()
const emit = defineEmits<{ close: []; trusted: [server: SSHServerView] }>()

const canManage = computed(() => props.server.access.manage)
const mismatch = computed(() => !props.changed && !!props.facts.trustedFingerprint)
const title = computed(() => (props.changed ? t('sshsrv.trust.changed') : t('sshsrv.trust.title')))
const busy = ref(false)
const err = ref('')

async function trust() {
  if (busy.value || !canManage.value) return
  busy.value = true
  err.value = ''
  try {
    const out = await trustSSHHostKey(props.server.serverId, { expectedVersion: props.server.version, algorithm: props.facts.algorithm, fingerprint: props.facts.fingerprint })
    emit('trusted', out)
  } catch (e) {
    err.value = sshErrorText(e instanceof SSHServerError ? e.code : '')
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <ServerDialogShell :title="title" :busy="busy" testid="ssh-hostkey-dialog" @close="emit('close')" @submit="trust">
    <template #head><p class="sd-note">{{ server.name }} · {{ server.username }}@{{ server.host }}:{{ server.port }}</p></template>
    <p v-if="mismatch" class="sd-note" data-testid="ssh-hostkey-mismatch">{{ t('sshsrv.trust.mismatch') }}</p>
    <p v-if="changed" class="sd-note" data-testid="ssh-hostkey-warn">{{ t('sshsrv.trust.warn') }}</p>
    <p v-if="mismatch && facts.trustedFingerprint" class="sd-fp" data-testid="ssh-hostkey-typed"><small>{{ t('sshsrv.trust.typed') }}</small>{{ facts.trustedFingerprint }}</p>
    <p v-if="changed && facts.trustedFingerprint" class="sd-fp" data-testid="ssh-hostkey-was"><small>{{ t('sshsrv.trust.was') }}</small>{{ facts.trustedAlgorithm }} {{ facts.trustedFingerprint }}</p>
    <p class="sd-fp" data-testid="ssh-hostkey-now"><small>{{ changed ? t('sshsrv.trust.now') : t('sshsrv.f.identity') }}</small>{{ facts.algorithm }} {{ facts.fingerprint }}</p>
    <p class="sd-note">{{ t('sshsrv.trust.howCheck') }}</p>
    <p v-if="!canManage" class="sd-note" data-testid="ssh-hostkey-askowner">{{ t('sshsrv.trust.askOwner') }}</p>
    <p class="sd-err" role="alert" data-testid="ssh-hostkey-err">{{ err }}</p>
    <template #actions>
      <template v-if="canManage">
        <button type="button" class="sd-btn" :disabled="busy" data-testid="ssh-hostkey-cancel" @click="emit('close')">{{ t('common.cancel') }}</button>
        <button type="submit" class="sd-btn primary" :disabled="busy" data-testid="ssh-hostkey-trust">{{ changed ? t('sshsrv.trust.accept') : t('sshsrv.trust.ok') }}</button>
      </template>
      <button v-else type="button" class="sd-btn primary" data-testid="ssh-hostkey-gotit" @click="emit('close')">{{ t('sshsrv.trust.gotIt') }}</button>
    </template>
  </ServerDialogShell>
</template>
