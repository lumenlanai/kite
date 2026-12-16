// 预览页入口：/preview.html?scene=<场景>[&case=<状态>]，只挂一个组件的几种状态。
// 场景写在 scenes/ 下，一份一个文件，按需加载；没有 scene 或认不出就列出全部场景。
import { h, type Component, type VNode } from 'vue'
import { bootPreview } from './boot'

/** 一个场景：一个组件，加上要看的几种状态（props，需要示例数据时先跑 seed）。 */
export interface Scene {
  component: Component
  cases: Record<string, { props: Record<string, unknown>; seed?: () => void | Promise<void> }>
}
type SceneModule = { default: Scene }

const scenes = import.meta.glob<SceneModule>('./scenes/*.ts')
const idOf = (path: string) => path.replace(/^\.\/scenes\//, '').replace(/\.ts$/, '')
const root = document.getElementById('app')!

function showText(text: string): void {
  const pre = document.createElement('pre')
  pre.textContent = text
  root.replaceChildren(pre)
}

async function run(): Promise<void> {
  const query = new URLSearchParams(location.search)
  const id = query.get('scene') ?? ''
  const path = Object.keys(scenes).find((p) => idOf(p) === id)
  if (!path) return showText(['scenes:', ...Object.keys(scenes).map(idOf)].join('\n'))
  const scene = (await scenes[path]!()).default
  const only = query.get('case')
  const names = Object.keys(scene.cases).filter((name) => !only || name === only)
  const cell = (name: string): VNode => h('figure', { 'data-case': name, style: 'margin:0;display:flex;flex-direction:column;align-items:flex-start;gap:8px' }, [
    h(scene.component, scene.cases[name]!.props),
    h('figcaption', { style: 'font:12px monospace' }, name),
  ])
  const app = await bootPreview(() => h('div', { style: 'display:flex;flex-wrap:wrap;gap:24px;padding:24px' }, names.map(cell)))
  for (const name of names) await scene.cases[name]!.seed?.()
  app.mount(root)
}

run().catch((error: unknown) => {
  console.error('[preview]', error)
  showText(`preview failed: ${error instanceof Error ? error.message : String(error)}`)
})
