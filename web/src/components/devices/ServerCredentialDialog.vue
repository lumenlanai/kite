<script setup lang="ts">
// 填写 / 更换密码或私钥。原文只在这个弹框的输入框里出现一次：保存后立即清空，界面和智能体都读不回。
// 密码少于 8 个字节云鸢不能保存（保证输出遮挡总能生效），这里先挡一次，服务端同样会拒。
import { computed, onBeforeUnmount, ref } from 'vue'
import { t } from '../../i18n'
import { setSSHCredential, sshErrorText, SSHServerError } from '../../api/sshServers'
import type { SSHServerView } from '../../wire/sshServers'
import ServerDialogShell from './ServerDialogShell.vue'

const props = defineProps<{ server: SSHServerView }>()
const emit = defineEmits<{ close: []; saved: []; edit: [] }>()

const method = ref<'password' | 'key'>(props.server.authMethod)
const password = ref('')
const privateKey = ref('')
const passphrase = ref('')
const busy = ref(false)
const err = ref('')

const short = computed(() => method.value === 'password' && password.value !== '' && new TextEncoder().encode(password.value).length < 8)
const filled = computed(() => (method.value === 'password' ? password.value !== '' : privateKey.value.trim() !== ''))
const shownErr = computed(() => (short.value ? t('sshsrv.cred.short') : err.value))
const wipe = () => {
  password.value = ''
  privateKey.value = ''
  passphrase.value = ''
}
onBeforeUnmount(wipe)

async function save() {
  if (busy.value || !filled.value || short.value) return
  busy.value = true
  err.value = ''
  try {
    await setSSHCredential(props.server.serverId, {
      expectedVersion: props.server.version,
      authMethod: method.value,
      ...(method.value === 'password' ? { password: password.value } : { privateKey: privateKey.value, ...(passphrase.value ? { passphrase: passphrase.value } : {}) }),
    })
    wipe()
    emit('saved')
  } catch (e) {
    err.value = sshErrorText(e instanceof SSHServerError ? e.code : '')
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <ServerDialogShell :title="t('sshsrv.cred.title')" :busy="busy" testid="ssh-cred-dialog" @close="emit('close')" @submit="save">
    <template #head><p class="sd-note">{{ server.name }} · {{ server.username }}@{{ server.host }}:{{ server.port }}</p></template>
    <!-- 用户名只读；要改去编辑弹框（改了登录目标，保存后会接着回到这里填密码）。 -->
    <div class="sd-user" data-testid="ssh-cred-user">
      <span>{{ t('sshsrv.cred.user') }}</span><b>{{ server.username }}</b>
      <button type="button" class="sd-btn" :disabled="busy" data-testid="ssh-cred-user-edit" @click="emit('edit')">{{ t('sshsrv.cred.userEdit') }}</button>
    </div>
    <div class="sd-seg" role="radiogroup" :aria-label="t('sshsrv.f.auth')">
      <label><input v-model="method" type="radio" value="password" data-testid="ssh-cred-method-password" />{{ t('sshsrv.f.password') }}</label>
      <label><input v-model="method" type="radio" value="key" data-testid="ssh-cred-method-key" />{{ t('sshsrv.f.privateKey') }}</label>
    </div>
    <label v-if="method === 'password'" class="sd-field"><span>{{ t('sshsrv.f.password') }}</span><input v-model="password" class="sd-input" type="password" autocomplete="new-password" data-testid="ssh-cred-password" /></label>
    <template v-else>
      <label class="sd-field"><span>{{ t('sshsrv.f.privateKey') }}</span><textarea v-model="privateKey" class="sd-input mono" spellcheck="false" autocomplete="off" data-testid="ssh-cred-key"></textarea></label>
      <label class="sd-field"><span>{{ t('sshsrv.f.passphrase') }}</span><input v-model="passphrase" class="sd-input" type="password" autocomplete="new-password" data-testid="ssh-cred-passphrase" /></label>
    </template>
    <p class="sd-note" data-testid="ssh-cred-note">{{ t('sshsrv.cred.note') }}</p>
    <p class="sd-err" role="alert" data-testid="ssh-cred-err">{{ shownErr }}</p>
    <template #actions>
      <button type="button" class="sd-btn" :disabled="busy" data-testid="ssh-cred-cancel" @click="emit('close')">{{ t('common.cancel') }}</button>
      <button type="submit" class="sd-btn primary" :disabled="busy || !filled || short" data-testid="ssh-cred-save">{{ t('common.save') }}</button>
    </template>
  </ServerDialogShell>
</template>
