import { createApp } from 'vue'
import { createKiteApp } from '../../packages/kite-app-ui/src'
import OpsApp from './OpsApp.vue'

// 加载即握手；样式库的样式随上面的 import 一起进单文件产物。
const app = createKiteApp(undefined, { name: 'ops', version: '1.1.4' })
void app.ready.catch(() => {}).then(() => createApp(OpsApp, { app }).mount('#app'))
