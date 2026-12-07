// 登录跳转要带去登录页的回流参数：标准 utm_*，加分享页「我也来做一个」带来的分享码 fromShare。
// 其余 query 一律不带——登录之后落回的 redirect 里本来就有完整地址，这里只保证登录页自己的地址上也有来源，记来源时读得到。
const CAMPAIGN_KEYS = ['utm_source', 'utm_medium', 'utm_campaign', 'utm_content', 'utm_id', 'fromShare']

export function campaignQuery(query: Record<string, unknown>): Record<string, string> {
  const out: Record<string, string> = {}
  for (const key of CAMPAIGN_KEYS) {
    const value = query[key]
    if (typeof value === 'string' && value !== '') out[key] = value
  }
  return out
}
