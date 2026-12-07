// token 不落 URL 可验证子集：断言一个 URL（或回跳片段）不含敏感令牌。
// PKCE 授权码流的回跳应只含 code / state（auth.ts startPKCE → /callback?code=&state=），绝不含
// access_token / refresh_token / id_token / token。供测试与 dev 守卫断言「token 不经 URL/hash 暴露」。

const SENSITIVE = ['access_token', 'refresh_token', 'id_token', 'token']

// assertNoTokenLeak 返回 url 是否「不含」敏感令牌片段（true = 干净）。空串视为干净。
export function assertNoTokenLeak(url: string): boolean {
  if (!url) return true
  return !SENSITIVE.some((name) => new RegExp(`(^|[?#&])${name}=`, 'i').test(url))
}
