<script setup lang="ts">
// 「分享此机器」对话框（仿 OnboardModal）：手机号 + 可打开的目录 + 知情告知三条勾选才提交。
// 文案绝无「安全边界/隔离/沙箱/不可逾越」（AC-23/24）——交出去的是使用权，给的是你信任的人。
// 目录那两句原来写成「软引导」「留空 = 不预设引导目录」，把它说小了：选中的目录**决定**对方在
// 云鸢界面里能打开哪些文件（服务端按它拦），留空就是整台机器都能打开；拦不住的是智能体自带的终端，
// 这一条照旧在知情告知里说清。放开被分享者的文件页之后，这个差别用户第一次看得见，文案必须说准。
import { ref, computed, onMounted } from 'vue'
import { t } from '../i18n'
import DirPicker from './DirPicker.vue'
import KSelect from './ui/KSelect.vue'
import { createShare, type ShareInviteLink } from '../api/shares'
import { isOpPwCancelled } from '../api/opPassword'
import type { Machine } from '../wire/view'
import { shareRosterHook, type ShareMember } from '@lumenlanai/kite-web/hooks'
import { toast } from '../composables/useToast'

const props = defineProps<{ machine: Machine }>()
const emit = defineEmits<{ close: [] }>()

// 插件给了名单（内网团队版：对象是同团队的成员）：立即生效，不发邀请链接。
const rosterHook = shareRosterHook()
const team = !!rosterHook
const roster = ref<ShareMember[]>([])
const granteeId = ref('')
onMounted(async () => {
  if (!rosterHook) return
  try {
    roster.value = await rosterHook.load()
  } catch {
    roster.value = []
  }
})
const phone = ref('')
const dirs = ref<string[]>([])
const expiry = ref<'' | '7d' | '30d'>('')
const consent = ref(false)
const browsing = ref(false)
const submitting = ref(false)
const err = ref('')
const result = ref<ShareInviteLink | null>(null)
const copied = ref(false)
const expiryOptions = computed(() => [
  { value: '', label: t('share.dialog.expiry.forever') },
  { value: '7d', label: t('share.dialog.expiry.7d') },
  { value: '30d', label: t('share.dialog.expiry.30d') },
])

const machineName = computed(() => props.machine.displayName || props.machine.hostname || props.machine.id)
const phoneOk = computed(() => /^1\d{10}$/.test(phone.value.trim()))
const canSubmit = computed(() => (team ? !!granteeId.value : phoneOk.value) && consent.value && !submitting.value)

function addDir(path: string) {
  const p = path.trim()
  if (p && !dirs.value.includes(p)) dirs.value.push(p)
  browsing.value = false
}
function removeDir(i: number) {
  dirs.value.splice(i, 1)
}

async function submit() {
  if (!canSubmit.value) return
  err.value = ''
  submitting.value = true
  try {
    if (rosterHook) {
      await rosterHook.share(props.machine.id, granteeId.value, dirs.value)
      toast(t('team.sh.done', { name: roster.value.find((m) => m.memberId === granteeId.value)?.displayName ?? '' }))
      emit('close')
      return
    }
    result.value = await createShare(props.machine.id, phone.value.trim(), dirs.value, [], expiry.value)
  } catch (e) {
    // 操作密码门主动取消 → 静默 no-op（未发起分享），不冒红字（BUG-06）。
    if (rosterHook) err.value = rosterHook.errorText(e)
    else if (!isOpPwCancelled(e)) err.value = (e as Error).message || t('share.dialog.submit')
  } finally {
    submitting.value = false
  }
}

function copyLink() {
  if (!result.value) return
  if (navigator.clipboard) navigator.clipboard.writeText(result.value.inviteUrl)
  copied.value = true
  setTimeout(() => (copied.value = false), 1400)
}

const inviteDays = computed(() => {
  if (!result.value) return 7
  const ms = new Date(result.value.expiresAt).getTime() - Date.now()
  return Math.max(1, Math.round(ms / 86400000))
})
</script>

<template>
  <div class="share-overlay" @click.self="emit('close')">
    <div class="share-card" role="dialog" aria-modal="true">
      <!-- 第一步：输入 -->
      <template v-if="!result">
        <div class="sc-title">{{ t('share.dialog.title', { name: machineName }) }}</div>

        <template v-if="team">
          <label class="sc-label">{{ t('team.sh.who') }}</label>
          <KSelect :model-value="granteeId" @update:model-value="granteeId = $event as string" :options="roster.map((m) => ({ value: m.memberId, label: m.displayName }))" placeholder="—" :label="t('team.sh.who')" testid="team-share-who" />
        </template>
        <template v-else>
          <label class="sc-label">{{ t('share.dialog.phoneLabel') }}</label>
          <input
            v-model="phone"
            class="sc-input"
            inputmode="numeric"
            :placeholder="t('share.dialog.phonePlaceholder')"
            maxlength="11"
          />
        </template>

        <label class="sc-label">{{ t('share.dialog.dirsLabel') }}</label>
        <div class="sc-dirs">
          <div v-if="dirs.length === 0" class="sc-dirs-empty">{{ t('share.dialog.dirsEmpty') }}</div>
          <div v-for="(d, i) in dirs" :key="d" class="sc-dir-row">
            <span class="sc-dir-path">{{ d }}</span>
            <button class="sc-dir-x" :aria-label="'×'" @click="removeDir(i)">×</button>
          </div>
          <button class="sc-add" @click="browsing = true">{{ t('share.dialog.dirsAdd') }}</button>
        </div>

        <template v-if="!team">
          <label class="sc-label">{{ t('share.dialog.expiryLabel') }}</label>
          <KSelect
            v-model="expiry"
            :options="expiryOptions"
            :label="t('share.dialog.expiryLabel')"
            testid="share-expiry"
          />
        </template>

        <!-- 知情告知（诚实表达，非安全承诺）：勾选才可提交 -->
        <div class="sc-consent">
          <div class="sc-consent-title">⚠ {{ t('share.dialog.consentTitle') }}</div>
          <p v-if="team" class="sc-consent-list">{{ t('team.sh.consent') }}</p>
          <ul v-else class="sc-consent-list">
            <li>{{ t('share.dialog.consent1') }}</li>
            <li>{{ t('share.dialog.consent2') }}</li>
            <li>{{ t('share.dialog.consent3') }}</li>
          </ul>
          <label class="sc-consent-check">
            <input v-model="consent" type="checkbox" />
            <span>{{ team ? t('team.sh.consentCheck') : t('share.dialog.consentCheck') }}</span>
          </label>
        </div>

        <div v-if="err" class="sc-err">{{ err }}</div>
        <div class="sc-acts">
          <button class="btn ghost" @click="emit('close')">{{ t('share.dialog.cancel') }}</button>
          <button class="btn ok" :disabled="!canSubmit" @click="submit">
            {{ submitting ? t('share.dialog.submitting') : t('share.dialog.submit') }}
          </button>
        </div>

        <DirPicker
          v-if="browsing"
          :machine-id="machine.id"
          modal
          @select="addDir"
          @close="browsing = false"
        />
      </template>

      <!-- 第二步：邀请链接 -->
      <template v-else>
        <div class="sc-title">{{ t('share.dialog.resultTitle') }}</div>
        <div class="sc-result-sub">{{ t('share.dialog.toPhone', { phone: result.phoneMasked }) }}</div>
        <div class="sc-hint">{{ t('share.dialog.resultHint') }}</div>
        <div class="device-link-row">
          <code class="sc-link">{{ result.inviteUrl }}</code>
          <button class="cmd-copy" @click="copyLink">
            {{ copied ? t('share.dialog.copied') : t('share.dialog.copy') }}
          </button>
        </div>
        <div class="sc-note">{{ t('share.dialog.resultNote', { days: inviteDays }) }}</div>
        <div class="sc-acts">
          <button class="btn ok" @click="emit('close')">{{ t('share.dialog.done') }}</button>
        </div>
      </template>
    </div>
  </div>
</template>

<style scoped>
/* 浅色主题（[真机反馈 #3]：原深色硬编码 --surface/#131a26 等在浅色主题下回落成深底+灰字看不清，
   全部对齐 .ctx-dialog 浅色范式）。 */
.share-overlay {
  position: fixed;
  inset: 0;
  background: rgba(var(--mask-rgb), 0.4);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: var(--z-dialog);
}
.share-card {
  width: min(520px, 92vw);
  max-height: 88vh;
  overflow: auto;
  background: var(--paper-2);
  color: var(--ink);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 22px 24px;
  box-shadow: 0 18px 48px rgba(var(--shadow-rgb), 0.22);
}
.sc-title {
  font-size: 16px;
  font-weight: 600;
  color: var(--ink);
  margin-bottom: 14px;
}
.sc-label {
  display: block;
  font-size: 12.5px;
  color: var(--ink-2);
  margin: 12px 0 5px;
}
.sc-input {
  width: 100%;
  box-sizing: border-box;
  padding: 8px 10px;
  border-radius: 8px;
  border: 1px solid var(--line);
  background: var(--paper);
  color: var(--ink);
  font-size: 13.5px;
  font-family: inherit;
}
.sc-input:focus {
  outline: none;
  border-color: var(--azure);
}
.sc-dirs {
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 8px;
  background: var(--paper);
}
.sc-dirs-empty {
  font-size: 12px;
  color: var(--ink-faint);
  padding: 2px 4px 8px;
}
.sc-dir-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 3px 4px;
}
.sc-dir-path {
  font-family: var(--mono, monospace);
  font-size: 12.5px;
  color: var(--ink);
  word-break: break-all;
}
.sc-dir-x {
  border: none;
  background: transparent;
  color: var(--ink-faint);
  cursor: pointer;
  font-size: 16px;
  line-height: 1;
}
.sc-dir-x:hover {
  color: var(--ink-2);
}
.sc-add {
  margin-top: 4px;
  border: 1px dashed var(--azure-soft);
  background: transparent;
  color: var(--azure);
  border-radius: 7px;
  padding: 5px 10px;
  cursor: pointer;
  font-size: 12.5px;
}
.sc-add:hover {
  background: var(--azure-wash);
}
.sc-consent {
  margin-top: 14px;
  border: 1px solid var(--gold-line);
  background: var(--gold-wash);
  border-radius: 9px;
  padding: 11px 13px;
}
.sc-consent-title {
  font-size: 13px;
  font-weight: 600;
  color: var(--gold-ink);
  margin-bottom: 6px;
}
.sc-consent-list {
  margin: 0 0 8px;
  padding-left: 18px;
  font-size: 12.5px;
  line-height: 1.55;
  color: var(--ink-2);
}
.sc-consent-list li {
  margin-bottom: 4px;
}
.sc-consent-check {
  display: flex;
  gap: 8px;
  align-items: flex-start;
  font-size: 12.8px;
  color: var(--ink);
  cursor: pointer;
}
.sc-err {
  margin-top: 10px;
  color: var(--vermilion);
  font-size: 12.5px;
}
.sc-acts {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
  margin-top: 16px;
}
.btn {
  padding: 7px 16px;
  border-radius: 8px;
  border: 1px solid var(--line);
  cursor: pointer;
  font-size: 13px;
  font-family: inherit;
  background: var(--paper-2);
  color: var(--ink-2);
}
.btn.ghost {
  background: var(--paper-2);
  color: var(--ink-2);
}
.btn.ghost:hover {
  background: var(--paper-3);
}
.btn.ok {
  background: var(--azure);
  border-color: var(--azure);
  color: var(--on-accent);
}
.btn.ok:hover {
  background: var(--azure-strong);
}
.btn.ok:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
.sc-result-sub {
  font-size: 13px;
  color: var(--azure-strong);
  margin-bottom: 8px;
}
.sc-hint,
.sc-note {
  font-size: 12.5px;
  color: var(--ink-faint);
  line-height: 1.5;
  margin: 8px 0;
}
.device-link-row {
  display: flex;
  gap: 8px;
  align-items: center;
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 8px 10px;
}
.sc-link {
  flex: 1;
  font-family: var(--mono, monospace);
  font-size: 12px;
  color: var(--ink);
  word-break: break-all;
}
.cmd-copy {
  border: 1px solid var(--line);
  background: var(--paper-2);
  color: var(--azure);
  border-radius: 7px;
  padding: 5px 11px;
  cursor: pointer;
  font-size: 12.5px;
  white-space: nowrap;
}
.cmd-copy:hover {
  border-color: var(--azure-soft);
  background: var(--azure-wash);
}
</style>
