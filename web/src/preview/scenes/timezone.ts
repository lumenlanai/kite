// 时区预览场景：账号时区和这台设备不一样时的自动弹框与设置页，给几何门 ui18 量。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { defineComponent, h, ref, type PropType } from 'vue'
import BotEditDialog from '../../components/bots/BotEditDialog.vue'
import SettingsDialog from '../../components/settings/SettingsDialog.vue'
import { configureMockTimezone } from '../../api/botsMockApi'
import { useBotsStore } from '../../stores/bots'
import { useFleetStore } from '../../stores/fleet'
import { useSettingsUiStore } from '../../stores/settingsUi'
import type { Scene } from '../main'
import { clientTimeZone } from '../../util/timezone'
import type { BotView } from '../../wire/events'
import type { Machine } from '../../wire/view'

const machine = {
  id: 'PC-A', displayName: '工作室主力机', online: true, pending: 0, owned: true, supportedAgents: [],
  agents: [{ name: 'codex', vendor: 'codex', state: 'idle', caps: { automation: { carrier: 'oneshot', files: 'readOnly', resume: false, effort: false, tools: true, cost: false, model: false } } }],
} as unknown as Machine

// 「电脑上的文件」二选一：能改的一家，和还没更新云鸢的一台。
const filesBot: BotView = {
  botId: 'bot_files', name: '清理临时文件', brief: '清理 /tmp：删掉 7 天没动过的普通文件，再删掉因此变空的文件夹。不碰锁文件、通信文件、链接，不碰名字以 kite- 或 claude- 开头的。最后写腾出多少空间、哪些没删掉。', triggers: [{ kind: 'daily', time: '04:00' }], machineId: 'PC-A', agent: 'grok', workdir: '~',
  offline: 'skip', services: [], deliver: { decide: false, notify: true, notifyWhen: 'issues' }, limits: { runUsdMicros: 0, monthUsdMicros: 0, runMinutes: 20, monthRuns: 30 },
  state: 'enabled', running: false, monthUsdMicros: 0, monthRuns: 2, costReported: false, waitingConfirms: 0, machineOnline: true, rev: 1, createdAt: '2026-12-01T00:00:00Z', updatedAt: '2026-12-01T00:00:00Z',
}
async function seedFiles(updated: boolean) {
  configureMockTimezone({ zone: clientTimeZone() })
  const automation = { carrier: 'oneshot', files: 'readOnly', resume: false, effort: false, tools: false, cost: false, model: false }
  useFleetStore().machines = [{ ...machine, displayName: 'ubuntu', agents: [{ name: 'grok', vendor: 'grok', state: 'idle', caps: { automation, ...(updated ? { automationWrite: { cap: { ...automation, files: 'write' } } } : {}) } }] } as unknown as Machine]
  await useBotsStore().loadOptions()
}

async function seedForm(many: boolean) {
  configureMockTimezone({ zone: 'UTC', many })
  useFleetStore().machines = [machine]
  await useBotsStore().loadOptions()
}

const Frame = defineComponent({
  props: { settings: { type: Boolean, default: false }, bot: { type: Object as PropType<BotView | null>, default: null } },
  setup(props) {
    const formOpen = ref(true)
    const ui = useSettingsUiStore()
    return () => {
      if (!props.settings) return h(BotEditDialog, { open: formOpen.value, bot: props.bot, onClose: () => (formOpen.value = false) })
      return ui.present ? h(SettingsDialog) : null
    }
  },
})

const scene: Scene = {
  component: Frame,
  cases: {
    form: { props: {}, seed: () => seedForm(false) },
    'form-many': { props: {}, seed: () => seedForm(true) },
    files: { props: { bot: filesBot }, seed: () => seedFiles(true) },
    'files-outdated': { props: { bot: filesBot }, seed: () => seedFiles(false) },
    settings: {
      props: { settings: true },
      seed: () => {
        configureMockTimezone({ zone: 'UTC' })
        useSettingsUiStore().openAt('appearance')
      },
    },
  },
}
export default scene
