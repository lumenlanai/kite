// 视觉门夹具（仅 dev + mock 用）：sessionStorage 里的 kite.validation.<key>。
//   rejectRunOptions = model | effort → 起会话 / 开行动时，服务端拒绝所选的那一项（回对应的码），
//   用来在真实浏览器里看前端「已改用默认」的那一句。真服务端的严格校验不受影响。
export function mockRunOptionRejection(model?: string, effort?: string): string {
  let flag = ''
  try {
    flag = sessionStorage.getItem('kite.validation.rejectRunOptions') ?? ''
  } catch {
    return ''
  }
  if (flag === 'effort' && effort) return 'effort_unsupported'
  if (flag === 'model' && model) return 'invalid_model'
  return ''
}
