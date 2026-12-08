// 部署参数里属于网页的那一段（构建期由 vite 注入 __KITE_PROFILE__）。
// 取值优先级各处一致：window.__KITE_RUNTIME__ > 这里 > import.meta.env.VITE_* > 空；空就不渲染对应入口。
// 不在这里写任何域名：生产地址只在各版本自己的部署参数文件里出现。

export function buildProfile(): KiteRuntime {
  return typeof __KITE_PROFILE__ !== 'undefined' && __KITE_PROFILE__ ? __KITE_PROFILE__ : {}
}
