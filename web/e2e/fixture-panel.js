// 开发用夹具的状态切换面板：只给 e2e/ 下的夹具页用，不进产品组件、不碰产品样式（只读主题色变量）。
// 面板挂在 #app 之外，默认收起成左上角一个小标签；选了就改写地址里的参数并重载，页面仍按参数摆出那一态，
// 所以视觉门脚本直接带参数打开的网址照旧可用。
// fields：[{ key, label, options: [[值, 显示名], ...] }]，第一项是缺省值（缺省时不写进地址）。语言、主题两项由面板自带。
const OPEN_KEY = 'kite-fixture-panel-open'

export function mountFixturePanel(title, fields) {
  if (!import.meta.env.DEV) return
  const q = new URLSearchParams(location.search)
  if (q.get('panel') === '0') return
  const all = [
    ...fields,
    { key: 'lang', label: '语言', options: [['zh', '中文'], ['en', 'English']] },
    { key: 'theme', label: '主题', options: [['light', '浅色'], ['dark', '深色']] },
  ]
  let open = false
  try { open = sessionStorage.getItem(OPEN_KEY) === '1' } catch { /* 存不了就每次收起 */ }

  const root = document.createElement('div')
  root.dataset.testid = 'fixture-panel'
  root.style.cssText = [
    'position:fixed', 'top:8px', 'left:8px', 'z-index:2147483000', 'max-width:calc(100vw - 16px)',
    'font:12px/1.4 system-ui,sans-serif', 'color:var(--ink,#222)', 'background:var(--paper-2,#fff)',
    'border:1px solid var(--line,#ccc)', 'border-radius:8px', 'box-shadow:0 2px 10px rgba(0,0,0,.18)',
  ].join(';')

  const toggle = document.createElement('button')
  toggle.type = 'button'
  toggle.dataset.testid = 'fixture-panel-toggle'
  toggle.style.cssText = 'display:block;min-height:28px;padding:4px 10px;border:0;background:none;color:inherit;font:inherit;font-weight:600;cursor:pointer'

  const body = document.createElement('div')
  body.style.cssText = 'padding:4px 10px 10px;display:grid;grid-template-columns:auto minmax(0,1fr);gap:6px 8px;align-items:center'
  for (const f of all) {
    const label = document.createElement('label')
    label.textContent = f.label
    label.htmlFor = `fixture-panel-${f.key}`
    const select = document.createElement('select')
    select.id = `fixture-panel-${f.key}`
    select.dataset.testid = `fixture-panel-${f.key}`
    select.style.cssText = 'min-height:28px;max-width:100%;font:inherit;color:inherit;background:var(--paper,#fff);border:1px solid var(--line,#ccc);border-radius:6px'
    for (const [value, text] of f.options) select.append(new Option(text, value))
    const cur = q.get(f.key)
    select.value = cur && f.options.some(([v]) => v === cur) ? cur : f.options[0][0]
    select.addEventListener('change', () => {
      const next = new URLSearchParams(location.search)
      if (select.value === f.options[0][0] && f.key !== 'lang' && f.key !== 'theme') next.delete(f.key)
      else next.set(f.key, select.value)
      try { sessionStorage.setItem(OPEN_KEY, '1') } catch { /* 无所谓 */ }
      location.search = next.toString()
    })
    body.append(label, select)
  }

  const render = () => {
    toggle.textContent = open ? `${title} ▴` : `${title} ▾`
    toggle.setAttribute('aria-expanded', String(open))
    body.style.display = open ? 'grid' : 'none'
  }
  toggle.addEventListener('click', () => {
    open = !open
    try { sessionStorage.setItem(OPEN_KEY, open ? '1' : '0') } catch { /* 无所谓 */ }
    render()
  })
  render()
  root.append(toggle, body)
  document.body.append(root)
}
