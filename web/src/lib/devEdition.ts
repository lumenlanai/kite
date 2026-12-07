// 开发时用地址栏切部署形态：?edition=<版本> 记在本页会话里，之后换页也保持。这份代码里没有的版本按缺省版本启动（见 main.ts）。生产构建里整段摇树。
if (import.meta.env.DEV && typeof window !== 'undefined') {
  try {
    const q = new URLSearchParams(location.search).get('edition')
    if (q) sessionStorage.setItem('kite.dev.edition', q)
    const e = q || sessionStorage.getItem('kite.dev.edition')
    if (e === 'team' || e === 'solo') {
      window.__KITE_RUNTIME__ = { ...window.__KITE_RUNTIME__, edition: e }
    }
  } catch {
    /* 没有 sessionStorage 时按缺省版本 */
  }
}
