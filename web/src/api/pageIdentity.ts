// 本页的标识：每次打开页面生成一次。发消息时带给服务端，送达结果的提示只给发起它的这一页。
export const PAGE_ID: string = (() => {
  try {
    return crypto.randomUUID()
  } catch {
    return `page-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`
  }
})()
