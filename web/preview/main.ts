// PROTOTYPE (tmp/d-mock-proto)：只挂一个场景，不起整个应用。
import { createApp, h } from 'vue'
import { createPinia } from 'pinia'
import '../src/styles/kite.css'
import '../src/styles/workbench.css'
import '../src/styles/sessionPolish.css'
import '../src/styles/statusMotion.css'

const scenes = import.meta.glob<{ default: { component: unknown; cases: Record<string, Record<string, unknown>> } }>('./scenes/*.ts')
const name = new URLSearchParams(location.search).get('scene') ?? 'agent-mark'
const mod = await scenes[`./scenes/${name}.ts`]()
const { component, cases } = mod.default
const app = createApp({
  render: () => h('div', { style: 'display:flex;gap:24px;padding:24px;flex-wrap:wrap' },
    Object.entries(cases).map(([k, props]) => h('figure', { key: k }, [h(component as never, props), h('figcaption', k)]))),
})
app.use(createPinia())
app.mount('#app')
