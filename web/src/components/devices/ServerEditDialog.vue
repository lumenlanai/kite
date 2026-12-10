<script setup lang="ts">
// 添加 / 编辑服务器的弹框。添加：名称、地址、端口（默认 22）、远端用户、认证方式、范围（团队版管理者才有选择）、服务器身份（选填）。
// 编辑：范围只读；改了地址 / 端口 / 远端用户，保存后要重新填写密码或私钥——这一行是弹框里的固定行（不出现时只是看不见，不占新位置）。
import { computed, ref } from 'vue'
import { t } from '../../i18n'
import { newIdemKey } from '../../api/machineIdentity'
import { createSSHServer, sshErrorText, SSHServerError, updateSSHServer } from '../../api/sshServers'
import type { SSHServerView } from '../../wire/sshServers'
import KSelect from '../ui/KSelect.vue'
import ServerDialogShell from './ServerDialogShell.vue'

/** 添加时能选的范围（团队版管理者才会收到多于一项）。 */
export interface ServerScopeChoice {
  kind: 'personal' | 'team' | 'org'
  teamId?: string
  label: string
}

const props = defineProps<{ server?: SSHServerView; scopes?: ServerScopeChoice[]; prefill?: { name: string; host: string } }>()
const emit = defineEmits<{ close: []; saved: [server: SSHServerView, created: boolean] }>()

const editing = !!props.server
const name = ref(props.server?.name ?? props.prefill?.name ?? '')
const host = ref(props.server?.host ?? props.prefill?.host ?? '')
const port = ref(String(props.server?.port ?? 22))
const username = ref(props.server?.username ?? '')
const authMethod = ref<'password' | 'key'>(props.server?.authMethod ?? 'password')
const fingerprint = ref('')
const scopeKey = ref('0')
const scopeChoices = computed<ServerScopeChoice[]>(() => (props.scopes?.length ? props.scopes : [{ kind: 'personal', label: t('sshsrv.scope.personal') }]))
const scopeOptions = computed(() => scopeChoices.value.map((c, i) => ({ value: String(i), label: c.label })))
const idemKey = newIdemKey()

const busy = ref(false)
const err = ref('')
const portNum = computed(() => Number(port.value))
const portOk = computed(() => /^\d{1,5}$/.test(port.value) && portNum.value >= 1 && portNum.value <= 65535)
const valid = computed(() => !!name.value.trim() && !!host.value.trim() && !!username.value.trim() && portOk.value)
const retargeted = computed(() => editing && (host.value.trim() !== props.server!.host || portNum.value !== props.server!.port || username.value.trim() !== props.server!.username))
const changed = computed(() => !editing || retargeted.value || name.value.trim() !== props.server!.name)

async function save() {
  if (busy.value || !valid.value || !changed.value) return
  busy.value = true
  err.value = ''
  try {
    if (editing) {
      const s = props.server!
      const out = await updateSSHServer(s.serverId, {
        expectedVersion: s.version,
        ...(name.value.trim() !== s.name ? { name: name.value.trim() } : {}),
        ...(host.value.trim() !== s.host ? { host: host.value.trim() } : {}),
        ...(portNum.value !== s.port ? { port: portNum.value } : {}),
        ...(username.value.trim() !== s.username ? { username: username.value.trim() } : {}),
      })
      emit('saved', out, false)
    } else {
      const sc = scopeChoices.value[Number(scopeKey.value)] ?? scopeChoices.value[0]!
      const out = await createSSHServer({
        idempotencyKey: idemKey,
        name: name.value.trim(),
        host: host.value.trim(),
        port: portNum.value,
        username: username.value.trim(),
        authMethod: authMethod.value,
        scope: { kind: sc.kind, ...(sc.teamId ? { teamId: sc.teamId } : {}) },
        ...(fingerprint.value.trim() ? { hostKeyFingerprint: fingerprint.value.trim() } : {}),
      })
      emit('saved', out, true)
    }
  } catch (e) {
    err.value = sshErrorText(e instanceof SSHServerError ? e.code : '')
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <ServerDialogShell :title="editing ? t('sshsrv.edit.editTitle') : t('sshsrv.edit.addTitle')" :busy="busy" testid="ssh-edit-dialog" @close="emit('close')" @submit="save">
    <label class="sd-field"><span>{{ t('sshsrv.f.name') }}</span><input v-model="name" class="sd-input" type="text" maxlength="80" autocomplete="off" spellcheck="false" data-testid="ssh-f-name" /></label>
    <div class="sd-row">
      <label class="sd-field"><span>{{ t('sshsrv.f.host') }}</span><input v-model="host" class="sd-input" type="text" autocomplete="off" spellcheck="false" data-testid="ssh-f-host" /></label>
      <label class="sd-field"><span>{{ t('sshsrv.f.port') }}</span><input v-model="port" class="sd-input" type="text" inputmode="numeric" autocomplete="off" data-testid="ssh-f-port" /></label>
    </div>
    <label class="sd-field"><span>{{ t('sshsrv.f.user') }}</span><input v-model="username" class="sd-input" type="text" autocomplete="off" spellcheck="false" data-testid="ssh-f-user" /></label>
    <div v-if="!editing" class="sd-field">
      <span>{{ t('sshsrv.f.auth') }}</span>
      <div class="sd-seg" role="radiogroup" :aria-label="t('sshsrv.f.auth')">
        <label><input v-model="authMethod" type="radio" value="password" data-testid="ssh-f-auth-password" />{{ t('sshsrv.f.password') }}</label>
        <label><input v-model="authMethod" type="radio" value="key" data-testid="ssh-f-auth-key" />{{ t('sshsrv.f.privateKey') }}</label>
      </div>
    </div>
    <div v-if="editing || scopeChoices.length > 1" class="sd-field">
      <span>{{ t('sshsrv.f.scope') }}</span>
      <p v-if="editing" class="sd-ro" data-testid="ssh-f-scope-ro">{{ server!.scope.kind === 'personal' ? t('sshsrv.scope.personal') : server!.scope.kind === 'org' ? t('sshsrv.scope.allTeams') : t('sshsrv.scope.team', { team: server!.scope.label }) }}</p>
      <KSelect v-else v-model="scopeKey" :options="scopeOptions" :label="t('sshsrv.f.scope')" testid="ssh-f-scope" />
    </div>
    <label v-if="!editing" class="sd-field"><span>{{ t('sshsrv.f.identityOpt') }}</span><input v-model="fingerprint" class="sd-input mono" type="text" placeholder="SHA256:…" autocomplete="off" spellcheck="false" data-testid="ssh-f-fp" /></label>
    <p v-if="editing" class="sd-note" :class="{ hide: !retargeted }" data-testid="ssh-retarget-note">{{ t('sshsrv.edit.retarget') }}</p>
    <p class="sd-err" role="alert" data-testid="ssh-edit-err">{{ err }}</p>
    <template #actions>
      <button type="button" class="sd-btn" :disabled="busy" data-testid="ssh-edit-cancel" @click="emit('close')">{{ t('common.cancel') }}</button>
      <button type="submit" class="sd-btn primary" :disabled="busy || !valid || !changed" data-testid="ssh-edit-save">{{ t('common.save') }}</button>
    </template>
  </ServerDialogShell>
</template>
