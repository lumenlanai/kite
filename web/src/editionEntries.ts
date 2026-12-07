// 各版入口清单：存在哪些版本目录就装哪些（eager：仍打进同一个包）。
// 单独成一个模块是为了求值顺序：Vite 把 eager glob 展开成静态导入并插到所在模块的最前面。放在 main.ts 里，
// 各版入口（连同它们引入的账号 SDK）会先于 lib/devEdition 求值，开发时 ?edition= 写进页面的版本就晚了一步。
// main.ts 先导入 lib/devEdition，再导入本模块，顺序由模块的导入顺序保证。
const entries = import.meta.glob<() => Promise<void>>('./editions/solo/main.ts', { eager: true, import: 'start' })

/** 这份代码里某一版的入口；没有那一版时返回 undefined。 */
export function editionEntry(edition: string): (() => Promise<void>) | undefined {
  return entries[`./editions/${edition}/main.ts`]
}
