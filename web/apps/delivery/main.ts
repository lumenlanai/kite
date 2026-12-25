import { createApp } from 'vue'
import { createKiteApp } from '../../packages/kite-app-ui/src'
import DeliveryApp from './DeliveryApp.vue'
import DeliveryRoot from './DeliveryRoot.vue'

const app = createKiteApp(undefined, { name: 'delivery', version: '1.0.0' })
// 请求发出后先把「正在读取」画出来，再等云鸢答复：云鸢只认页面加载完成之前到的请求，
// 什么都不画的话加载完成的消息会抢在请求前面，应用就被当成没有响应。
const waiting = createApp(DeliveryApp, { products: [], choices: { milestone: [], acceptance: [], repo: [] }, state: 'loading', place: { product: '', version: '' }, save: async () => '' })
waiting.mount('#app')
void app.ready.catch(() => {}).then(() => { waiting.unmount(); createApp(DeliveryRoot, { app }).mount('#app') })
