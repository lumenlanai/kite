<script setup lang="ts">
// 没有电脑接入时显示设备页空态，引导用户安装接入程序。
// 一键复制安装命令，并提示「装好后会自动出现在这里」。机器连上后设备页换成卡片，本组件随之卸下。
import { computed, onMounted, ref, watch } from 'vue'
import { onboardMachine, OnboardQuotaError } from '../api/onboard'
import { config } from '../api/config'
import { kiteCap } from '@lumenlanai/kite-web/hooks'
import { useAuthStore } from '../stores/auth'
import ReloginButton from './ReloginButton.vue'
import { useOnboardingStore } from '../stores/onboarding'
import { useSoloInstall } from '../composables/useSoloInstall'
import InstallSteps from './install/InstallSteps.vue'
import { useBrowserGuard } from '../composables/useBrowserGuard'
import { isInAppBrowser } from '../util/ua'
import { t } from '../i18n'

const emit = defineEmits<{ guide: [] }>()
const ob = useOnboardingStore()
const auth = useAuthStore()
// 单人版：命令自带一次性接入码，与「添加电脑」弹框共用同一张码；不签机器令牌，也没有授权向导。
// 单人版的命令区整个换成 InstallSteps（数据在 useSoloInstall）；下面其余部分只服务非单人版。
const byCode = kiteCap('enrollByCode')
const solo = useSoloInstall()
const { os: soloOs, steps: soloSteps, error: soloError, validityText: soloValidity, generating: soloGenerating, progress: soloProgress, failing: soloFailing } = solo

type OS = 'linux' | 'macos' | 'windows'
const osTabs: { id: OS; label: string }[] = [
  { id: 'linux', label: 'Linux' },
  { id: 'macos', label: 'macOS' },
  { id: 'windows', label: 'Windows' },
]
function detectOS(): OS {
  const ua = typeof navigator !== 'undefined' ? navigator.userAgent || '' : ''
  if (/Win/i.test(ua)) return 'windows'
  if (/Mac/i.test(ua)) return 'macos'
  return 'linux'
}
const os = ref<OS>(detectOS())
const installResult = ref<{ install: string; installPs1: string } | null>(null)
const installLoading = ref(false)
const installError = ref('')

// 安装命令：Windows 用 PowerShell 串、其余用 sh 串（与 OnboardModal 同源，命令由 relay 服务端决定不硬编码域名）。
const command = computed(() => {
  if (!installResult.value) return ''
  return os.value === 'windows' ? installResult.value.installPs1 : installResult.value.install
})

const copied = ref(false)
function copy() {
  if (!command.value || typeof navigator === 'undefined') return
  if (navigator.clipboard) void navigator.clipboard.writeText(command.value)
  copied.value = true
  setTimeout(() => (copied.value = false), 1400)
}

// 装机诚实降级：装 daemon 需桌面/系统浏览器——微信等内嵌壳里复制命令本身不拦（命令是文本），
// 但顶部插提示条 + 「在浏览器打开」入口（guard 命中弹降级卡，给复制链接/打开浏览器出口，红线 G1）。
const inApp = computed(() => isInAppBrowser())
const { guard } = useBrowserGuard()
function openInstallInBrowser() {
  guard('install', () => {})
}

async function loadInstall() {
  installError.value = ''
  installLoading.value = true
  try {
    if (config.mock) {
      const base = `${location.protocol}//${location.host}`
      installResult.value = {
        install: `curl -fsSL ${base}/install | sh`,
        installPs1: `powershell -NoProfile -ExecutionPolicy Bypass -Command "irm ${base}/install.ps1 | iex"`,
      }
      return
    }
    const resp = await onboardMachine({ machineId: '', agents: [] })
    installResult.value = { install: resp.install, installPs1: resp.installPs1 }
  } catch (e) {
    // 接入被拒时按码查本地化文案，未知原因由接口层兜底。
    if (e instanceof OnboardQuotaError) {
      installError.value = e.message
      return
    }
    // G1：诚实报错 + 可执行出口（重试 / 用向导手动输码），不静默假装。
    // 其余错误多来自浏览器自身（网络不可达、超时），它们的措辞由浏览器本地化，不是服务端文案。
    installError.value = e instanceof Error ? e.message : t('onboard.empty.error')
  } finally {
    installLoading.value = false
  }
}

// 空态出现就拉一次安装命令（组件只在没有电脑时挂载）；受限登录里签不出来，等换成普通登录再拉。
onMounted(() => watch(() => auth.webEntry, (restricted) => {
  if (restricted) solo.stop()
  else if (byCode) void solo.begin() // 手里有没过期、没用过的码就接着用，不另签
  else if (!installResult.value && !installLoading.value) void loadInstall()
}, { immediate: true }))
</script>

<template>
  <section class="activate" data-testid="dev-empty">
    <div class="activate-grid">
      <div class="activate-copy">
        <h1 class="activate-title">{{ t('onboard.empty.title') }}</h1>
        <p class="activate-lead">{{ t('onboard.empty.lead') }}</p>

        <div class="install-card">
          <div class="install-title">{{ t('onboard.empty.installTitle') }}</div>
          <ReloginButton v-if="auth.webEntry" class="wb-btn primary" />
          <template v-else>

          <!-- 微信/内嵌壳装机降级提示：装 daemon 需桌面，给「在浏览器打开」诚实出口。 -->
          <div v-if="inApp" class="install-inapp" data-testid="install-inapp">
            <span class="install-inapp-txt">{{ t('browserOnly.install.body') }}</span>
            <button type="button" class="install-inapp-btn" @click="openInstallInBrowser">
              {{ t('browserOnly.openBtn') }}
            </button>
          </div>

          <InstallSteps
            v-if="byCode"
            v-model:os="soloOs"
            embedded
            :steps="soloSteps"
            :validity-text="soloValidity"
            :regenerate-disabled="false"
            :generating="soloGenerating"
            :progress="soloProgress"
            :progress-error="soloFailing"
            :error="soloError"
            @regenerate="solo.regenerate()"
            @view="solo.view"
          />
          <template v-else>
            <div class="os-tabs" role="tablist">
              <button
                v-for="tab in osTabs"
                :key="tab.id"
                type="button"
                role="tab"
                class="os-tab"
                :class="{ on: os === tab.id }"
                :aria-selected="os === tab.id"
                @click="os = tab.id"
              >
                {{ tab.label }}
              </button>
            </div>

            <div v-if="installError" class="install-err">
              {{ installError }}
              <button type="button" class="retry" @click="loadInstall()">{{ t('onboard.empty.retry') }}</button>
            </div>
            <div v-else-if="installLoading && !installResult" class="install-loading">
              {{ t('onboard.empty.loading') }}
            </div>
            <div v-else class="cmd-box">
              <code class="cmd mono">{{ command }}</code>
              <button type="button" class="cmd-copy" @click="copy">
                {{ copied ? t('onboard.copied') : t('onboard.copy') }}
              </button>
            </div>
          </template>

          <p class="install-hint">{{ t('onboard.empty.installHint') }}</p>
          <button v-if="!byCode" type="button" class="wizard-link" @click="emit('guide')">
            {{ t('onboard.empty.guide') }}
          </button>
          </template>
        </div>

        <div v-if="!byCode && !auth.webEntry" class="waiting" role="status">
          <span class="wait-dot" aria-hidden="true"></span>
          <div class="waiting-text">
            <div class="waiting-title">{{ t('onboard.empty.waiting') }}</div>
            <div class="waiting-hint">{{ t('onboard.empty.waitingHint') }}</div>
          </div>
        </div>
      </div>

      <aside class="activate-aside">
        <div class="aside-cap">{{ t('onboard.empty.tourTitle') }}</div>
        <button type="button" class="tour-card" @click="ob.openTutorial()">
          <ol class="tour-steps">
            <li><span class="tour-num">1</span>{{ t('onboard.tutorial.step.addMachine.title') }}</li>
            <li><span class="tour-num">2</span>{{ t('onboard.tutorial.step.session.title') }}</li>
            <li><span class="tour-num">3</span>{{ t('onboard.tutorial.step.share.title') }}</li>
          </ol>
          <span class="tour-cta">{{ t('onboard.tutorial.cta') }} ›</span>
        </button>
      </aside>
    </div>
  </section>
</template>

<style scoped>
/* ── 空状态激活屏── */
.activate {
  padding: 8px 4px 24px;
}
/* 左主右辅两栏（不居中渐变 hero）：左 = 价值锤 + 安装命令 + 等待条；右 = 视频。窄屏堆叠。 */
.activate-grid {
  display: grid;
  grid-template-columns: minmax(0, 1.25fr) minmax(0, 1fr);
  gap: 28px;
  align-items: start;
  max-width: 940px;
}
@media (max-width: 900px) {
  .activate-grid {
    /* minmax(0, …)：长安装命令（Windows 那条）只在命令框里横向滚，不把整列撑出主区。 */
    grid-template-columns: minmax(0, 1fr);
    gap: 20px;
  }
}
.activate-title {
  font-size: 22px;
  font-weight: 650;
  line-height: 1.3;
  color: var(--ink);
  letter-spacing: -0.01em;
}
.activate-lead {
  margin-top: 10px;
  font-size: 13.5px;
  line-height: 1.7;
  color: var(--ink-2);
  max-width: 46ch;
}
.install-card {
  margin-top: 18px;
  border: 1px solid var(--line);
  border-radius: 12px;
  padding: 15px 16px;
  background: var(--paper);
}
.install-title {
  font-size: 12.5px;
  font-weight: 600;
  color: var(--ink-2);
}
/* 微信/内嵌壳装机降级提示条：金 wash「注意」语义，给「在浏览器打开」诚实出口。 */
.install-inapp {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  margin-top: 10px;
  padding: 8px 11px;
  border: 1px solid var(--gold-line);
  background: var(--gold-wash);
  border-radius: 8px;
}
.install-inapp-txt {
  flex: 1;
  min-width: 0;
  font-size: 12px;
  color: var(--gold-ink);
  line-height: 1.5;
}
.install-inapp-btn {
  flex: none;
  min-height: 32px;
  font-size: 12px;
  color: var(--azure);
  background: var(--paper-2);
  border: 1px solid var(--azure-soft);
  border-radius: 7px;
  padding: 5px 11px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.install-inapp-btn:hover {
  background: var(--azure-wash);
}
.os-tabs {
  display: flex;
  gap: 4px;
  margin: 10px 0 0;
  border-bottom: 1px solid var(--line);
}
.os-tab {
  font-size: 12.5px;
  color: var(--ink-2);
  background: none;
  border: none;
  border-bottom: 2px solid transparent;
  padding: 6px 12px;
  cursor: pointer;
  font-family: inherit;
}
.os-tab.on {
  color: var(--ink);
  font-weight: 600;
  border-bottom-color: var(--azure);
}
.cmd-box {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-top: 12px;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 10px 13px;
}
.cmd {
  flex: 1;
  min-width: 0;
  font-size: 12.5px;
  color: var(--cmd-ink);
  white-space: pre;
  overflow-x: auto;
  scrollbar-width: thin;
}
.cmd::-webkit-scrollbar {
  height: 5px;
}
.cmd::-webkit-scrollbar-thumb {
  background: transparent;
  border-radius: 3px;
}
.cmd:hover::-webkit-scrollbar-thumb,
.cmd:focus-within::-webkit-scrollbar-thumb {
  background: var(--line);
}
.cmd-copy {
  flex: none;
  font-size: 11.5px;
  color: var(--azure);
  background: var(--paper-2);
  border: 1px solid var(--azure-soft);
  border-radius: 7px;
  padding: 4px 11px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.cmd-copy:hover:not(:disabled) {
  background: var(--azure-wash);
}
.cmd-copy:disabled {
  opacity: 0.55;
  cursor: not-allowed;
}
.install-loading,
.install-err {
  margin-top: 12px;
  font-size: 12.5px;
  color: var(--ink-faint);
}
.install-err {
  color: var(--vermilion);
}
.retry {
  margin-left: 8px;
  font-size: 12px;
  color: var(--azure);
  background: none;
  border: 1px solid var(--azure-soft);
  border-radius: 6px;
  padding: 2px 9px;
  cursor: pointer;
  font-family: inherit;
}
.install-hint {
  margin-top: 11px;
  font-size: 11.5px;
  color: var(--ink-faint);
  line-height: 1.6;
}
.wizard-link {
  margin-top: 10px;
  font-size: 12.5px;
  color: var(--azure);
  background: none;
  border: none;
  padding: 0;
  cursor: pointer;
  font-family: inherit;
  text-decoration: underline;
  text-underline-offset: 2px;
}
.waiting {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  margin-top: 18px;
  padding: 12px 14px;
  border: 1px solid var(--azure-soft);
  background: var(--azure-wash);
  border-radius: 10px;
}
.wait-dot {
  flex: none;
  width: 9px;
  height: 9px;
  margin-top: 3px;
  border-radius: 50%;
  background: var(--azure);
  animation: wait-blink 1.4s ease-in-out infinite;
}
@keyframes wait-blink {
  0%,
  100% {
    opacity: 1;
  }
  50% {
    opacity: 0.35;
  }
}
@media (prefers-reduced-motion: reduce) {
  .wait-dot {
    animation: none;
  }
}
.waiting-title {
  font-size: 13px;
  font-weight: 600;
  color: var(--ink);
}
.waiting-hint {
  font-size: 11.5px;
  color: var(--ink-2);
  margin-top: 2px;
  line-height: 1.5;
}
.activate-aside {
  position: sticky;
  top: 8px;
}
.aside-cap {
  font-size: 12px;
  color: var(--ink-faint);
  margin-bottom: 8px;
}
/* 交互教程入口卡（替代旧价值视频）：三步速览 + CTA，点击开全屏分步动画。 */
.tour-card {
  display: block;
  width: 100%;
  text-align: left;
  background: var(--azure-wash);
  border: 1px solid var(--line);
  border-radius: 12px;
  padding: 16px;
  cursor: pointer;
  transition: border-color 0.18s, box-shadow 0.18s;
}
.tour-card:hover {
  border-color: var(--azure-soft);
  box-shadow: 0 10px 26px -12px rgba(var(--shadow-rgb), 0.3);
}
.tour-steps {
  list-style: none;
  margin: 0 0 14px;
  padding: 0;
  display: grid;
  gap: 10px;
}
.tour-steps li {
  display: flex;
  align-items: center;
  gap: 10px;
  font-size: 13px;
  color: var(--ink);
  font-weight: 600;
}
.tour-num {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 22px;
  height: 22px;
  border-radius: 50%;
  background: var(--azure);
  color: var(--on-accent);
  font-size: 12px;
  flex: none;
}
.tour-cta {
  display: inline-block;
  color: var(--azure-strong);
  font-size: 13px;
  font-weight: 600;
}
</style>
