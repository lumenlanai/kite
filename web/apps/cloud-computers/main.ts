import { createApp } from 'vue'
import { createKiteApp } from '../../packages/kite-app-ui/src'
import App from './src/App.vue'

const app = createKiteApp(undefined, { name: 'cloud-computers', version: '1.0.1' })
void app.ready.catch(() => {}).then(() => createApp(App, { app }).mount('#app'))
