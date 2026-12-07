// 「添加电脑」几何门的页面：挂真实的 InstallStepsDialog + InstallSteps（弹框形态）与 InstallSteps embedded（空设备页形态），
// 进度由页内桩按名字驱动；e2e/install-steps-geometry.mjs 通过 window.installHarness 切状态、量尺寸，人也可以直接在页里点。
// 只在 pnpm dev 下用。参数：?mode=dialog|embedded&lang=zh|en&os=macos|linux|windows&trust=1|0（trust=1 = 团队版：有信任步骤和底部说明）
// &scene=<状态名>（默认 W）指定起始状态；&panel=1 在页面左下角给出一排状态链接，人工过目时点着切（几何门不带这个参数）。
import { computed, createApp, defineComponent, h, nextTick, reactive } from 'vue'
import '../src/styles/kite.css'
import { locale, t } from '../src/i18n'
import InstallSteps from '../src/components/install/InstallSteps.vue'
import InstallStepsDialog from '../src/components/install/InstallStepsDialog.vue'

const q = new URLSearchParams(location.search)
const mode = q.get('mode') === 'embedded' ? 'embedded' : 'dialog'
const trust = q.get('trust') !== '0'
locale.value = q.get('lang') === 'en' ? 'en' : 'zh'
const NAME = 'workstation-room-204-'.repeat(4).slice(0, 64) // 64 字符的机器名
const FP = 'D7D15448'.repeat(8) // 64 位指纹，中间没有可断行的地方
const WIN_TRUST = `& { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor 3072; $h='192.0.2.20'; $f='${FP}'; $p=Join-Path $env:TEMP 'kite-team-ca.pem'; try { Invoke-WebRequest -UseBasicParsing -Uri ('https://'+$h+'/team-onboard/ca.pem') -OutFile $p } catch { [Net.ServicePointManager]::ServerCertificateValidationCallback = { $true }; Invoke-WebRequest -UseBasicParsing -Uri ('https://'+$h+'/team-onboard/ca.pem') -OutFile $p; [Net.ServicePointManager]::ServerCertificateValidationCallback = $null }; if ((Get-FileHash $p -Algorithm SHA256).Hash -ne $f) { Remove-Item $p; return }; certutil -user -addstore Root $p | Out-Null }`
const UNIX_TRUST = `curl -fsSL -o /tmp/kite-trust.sh 'https://192.0.2.20/team-onboard/install.sh' && sh /tmp/kite-trust.sh --device 'https://192.0.2.20' '${FP}'`
const INSTALL = {
  unix: `{ printf '%s\\n' 'url = "https://192.0.2.20/install"' 'header = "X-Kite-Install-Code: K-7F3Q9XPL2M"' | curl -fsSL -K - || printf '%s\\n' "printf '%s\\n' 'download failed' >&2; exit 1"; } | sh`,
  windows: `& { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor 3072; try { $s = irm -UseBasicParsing -Headers @{ 'X-Kite-Install-Code' = 'K-7F3Q9XPL2M' } 'https://192.0.2.20/install.ps1' } catch { Write-Host ('download failed: ' + $_.Exception.Message) -ForegroundColor Red; return }; iex $s }`,
}
const connected = { state: 'connected', machineId: 'm1', machineName: NAME } as const
const SCENES = {
  G: { generating: true, progress: null },
  W: { progress: { state: 'waiting' } },
  I: { progress: { state: 'installing' } },
  N: { progress: { state: 'connecting', machineId: 'm1', machineName: NAME } },
  C: { progress: connected },
  C0: { progress: { state: 'connected', machineId: 'm1' } },
  S: { progress: { state: 'stalled' } },
  O: { progress: { state: 'offline', machineId: 'm1', machineName: NAME } },
  O0: { progress: { state: 'offline', machineId: 'm1' } },
  'X-expired': { progress: { state: 'expired' } },
  'X-replaced': { progress: { state: 'replaced' } },
  'X-revoked': { progress: { state: 'revoked' } },
  'X-exhausted': { progress: { state: 'exhausted' } },
  U: { progress: { state: 'waiting' }, failing: true },
} as const
type Scene = keyof typeof SCENES
const live = new Set<Scene>(['G', 'W', 'I', 'S', 'U']) // 命令还能用的状态
const cfg = reactive({ scene: (q.get('scene') && q.get('scene')! in SCENES ? q.get('scene') : 'W') as Scene, os: (['macos', 'linux', 'windows'].includes(q.get('os') ?? '') ? q.get('os') : 'windows') as 'macos' | 'linux' | 'windows' })

const App = defineComponent({
  setup() {
    const steps = computed(() => {
      const win = cfg.os === 'windows'
      const install = { kind: 'install' as const, command: live.has(cfg.scene) || cfg.scene === 'G' ? (win ? INSTALL.windows : INSTALL.unix) : '' }
      return trust ? [{ kind: 'trust' as const, command: win ? WIN_TRUST : UNIX_TRUST }, install] : [install]
    })
    return () => {
      const s = SCENES[cfg.scene] as { generating?: boolean; progress: { state: string } | null; failing?: boolean }
      const steps_ = h(InstallSteps, {
        os: cfg.os,
        'onUpdate:os': (v: 'macos' | 'linux' | 'windows') => (cfg.os = v),
        steps: steps.value,
        validityText: live.has(cfg.scene) && cfg.scene !== 'G' ? t('onboard.code.validity', { min: 14 }) : '',
        regenerateDisabled: false,
        generating: !!s.generating,
        progress: s.progress,
        progressError: !!s.failing,
        embedded: mode === 'embedded',
        onRegenerate: () => {},
        onView: () => {},
      })
      if (mode === 'embedded') return h('div', { style: 'max-width:560px;margin:24px auto;padding:16px;border:1px solid var(--line);background:var(--paper-2)' }, [steps_])
      const note = trust ? () => h('p', { style: 'font-size:12px;color:var(--ink-2)' }, locale.value === 'en' ? 'Once added, only you can see this computer.' : '接入后，这台电脑只有你能看到，也可以分享给同一团队的同事。') : undefined
      return h(InstallStepsDialog, { title: t('dev.addComputer'), onClose: () => {} }, { default: () => steps_, note })
    }
  },
})
createApp(App).mount('#app')
if (q.get('panel') === '1') {
  const bar = document.createElement('div')
  bar.style.cssText = 'position:fixed;left:8px;bottom:8px;z-index:9999;display:flex;flex-wrap:wrap;gap:4px;max-width:calc(100vw - 16px);font:12px/1.4 sans-serif'
  for (const name of Object.keys(SCENES)) {
    const a = document.createElement('a')
    const u = new URL(location.href)
    u.searchParams.set('scene', name)
    a.href = u.toString()
    a.textContent = name
    a.style.cssText = `padding:2px 6px;border:1px solid #888;border-radius:4px;background:${name === cfg.scene ? '#ffd' : '#fff'};color:#222;text-decoration:none`
    bar.append(a)
  }
  document.body.append(bar)
}
;(window as unknown as { installHarness: unknown }).installHarness = {
  ready: true,
  scenes: Object.keys(SCENES),
  show: async (scene: Scene) => {
    cfg.scene = scene
    await nextTick()
    await nextTick()
  },
}
