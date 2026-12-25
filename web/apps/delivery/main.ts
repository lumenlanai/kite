import { createApp } from 'vue'
import { createKiteApp } from '../../packages/kite-app-ui/src'
import DeliveryRoot from './DeliveryRoot.vue'

const app = createKiteApp(undefined, { name: 'delivery', version: '1.2.0' })
void app.ready.catch(() => {}).then(() => createApp(DeliveryRoot, { app }).mount('#app'))
