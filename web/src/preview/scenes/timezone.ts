// 时区预览场景：账号时区和这台设备不一样时的自动弹框与设置页，给几何门 ui18 量。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { defineComponent, h, ref } from 'vue'
import BotEditDialog from '../../components/bots/BotEditDialog.vue'
import SettingsDialog from '../../components/settings/SettingsDialog.vue'
import { configureMockTimezone } from '../../api/botsMockApi'
import { useBotsStore } from '../../stores/bots'
import { useFleetStore } from '../../stores/fleet'
import { useSettingsUiStore } from '../../stores/settingsUi'
import type { Scene } from '../main'
import type { Machine } from '../../wire/view'

const machine = {
  id: 'PC-A', displayName: '工作室主力机', online: true, pending: 0, owned: true, supportedAgents: [],
  agents: [{ name: 'codex', vendor: 'codex', state: 'idle', caps: { automation: { carrier: 'oneshot', files: 'readOnly', resume: false, effort: false, tools: true, cost: false, model: false } } }],
} as unknown as Machine

async function seedForm(many: boolean) {
  configureMockTimezone({ zone: 'UTC', many })
  useFleetStore().machines = [machine]
  await useBotsStore().loadOptions()
}

const Frame = defineComponent({
  props: { settings: { type: Boolean, default: false } },
  setup(props) {
    const formOpen = ref(true)
    const ui = useSettingsUiStore()
    return () => {
      if (!props.settings) return h(BotEditDialog, { open: formOpen.value, bot: null, onClose: () => (formOpen.value = false) })
      return ui.present ? h(SettingsDialog) : null
    }
  },
})

const scene: Scene = {
  component: Frame,
  cases: {
    form: { props: {}, seed: () => seedForm(false) },
    'form-many': { props: {}, seed: () => seedForm(true) },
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
