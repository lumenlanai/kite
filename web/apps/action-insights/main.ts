import { createApp } from 'vue'
import { createKiteApp } from '../../packages/kite-app-ui/src'
import App from './src/App.vue'

const app = createKiteApp(undefined, { name: 'action-insights', version: '1.0.1' })
createApp(App, { app }).mount('#app')
