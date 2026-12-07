// 「克隆地址 → 仓库路径」解析，Go kit/gitremote.RepoPathFor 的镜像。
// 两端按同一套手写切分规则（不用 new URL() / url.Parse：两端归一规则不同，界面上的「将登记为 …」会与中继结论不一致），
// 共用 kit/gitremote/testdata/repo_path_cases.json 一张用例表；切分规则逐条与 Go 一致：
// 去查询串 / 片段 → 认协议与 scp 形 → 凭据 → 同服务（主机、有效端口、基础路径整段前缀）→ 去首尾 / 与一次 .git → 段规则。

export type RepoPathProblem = 'credentials' | 'other_service' | 'unrecognized' | 'path_shape'

interface Addr {
  /** 去括号、转小写的主机；认不出（或不是支持的协议）时为空串。 */
  host: string
  /** 端口（去前导 0）；http / https 没写时按协议默认 80 / 443；ssh 与漏写协议以外没有就是空串。 */
  port: string
  /** 主机之后的路径，原样（含开头的 /）。 */
  path: string
  ssh: boolean
  credentials: boolean
}

const SCP_LIKE = /^(?:([^@/]+)@)?([^:/]+):(.+)$/
const DRIVE_PATH = /^[A-Za-z]:[\\/]/
const REPO_SCHEME = /^([A-Za-z][A-Za-z0-9+.-]*):\/\//
// 与 Go unicode.IsSpace 同一个集合（不用 JS 的 \s：它多一个 U+FEFF、少一个 U+0085）。
const SPACE = '\\t\\n\\v\\f\\r \\u0085\\u00a0\\u1680\\u2000-\\u200a\\u2028\\u2029\\u202f\\u205f\\u3000'
const BAD_HOST = new RegExp(`[\\u0000-\\u0020\\u007f\\[\\]@\\\\%${SPACE}]`)
const BAD_SEGMENT = new RegExp(`[\\u0000-\\u0020\\u007f\\\\%?#${SPACE}]`)

const portDigits = (port: string) => /^\d+$/.test(port)
const chars = (s: string) => [...s].length

/** authority（不含 userinfo）切成主机与端口；认不出（缺主机、含非法字符、端口不是数字）valid = false。 */
function splitAuthority(authority: string): { host: string; port: string; valid: boolean } {
  const bad = { host: '', port: '', valid: false }
  let host: string
  let port = ''
  let hasPort = false
  if (authority.startsWith('[')) {
    const end = authority.indexOf(']')
    if (end < 0) return bad
    host = authority.slice(1, end)
    const rest = authority.slice(end + 1)
    if (rest !== '' && !rest.startsWith(':')) return bad
    if (rest.startsWith(':')) {
      hasPort = true
      port = rest.slice(1)
    }
  } else {
    const colon = authority.indexOf(':')
    host = colon < 0 ? authority : authority.slice(0, colon)
    if (colon >= 0) {
      hasPort = true
      port = authority.slice(colon + 1)
    }
  }
  if (host === '' || BAD_HOST.test(host)) return bad
  if (hasPort) {
    if (!portDigits(port)) return bad
    port = port.replace(/^0+/, '') || '0'
  }
  return { host: host.toLowerCase(), port, valid: true }
}

/** authority 里最后一个 @ 之前的部分（没有就是空串）；入参是 `://` 之后的全部。 */
function authorityUserinfo(rest: string): string {
  const slash = rest.indexOf('/')
  const authority = slash < 0 ? rest : rest.slice(0, slash)
  const at = authority.lastIndexOf('@')
  return at < 0 ? '' : authority.slice(0, at)
}

const EMPTY: Addr = { host: '', port: '', path: '', ssh: false, credentials: false }

/** 认出是地址（带协议、file:、scp 形、漏写协议的主机:端口/路径）就 isAddress = true；裸路径 false。 */
function splitAddress(input: string): { addr: Addr; isAddress: boolean } {
  const sm = REPO_SCHEME.exec(input)
  if (sm) {
    const scheme = sm[1]!.toLowerCase()
    const rest = input.slice(sm[0].length)
    const slash = rest.indexOf('/')
    let authority = slash < 0 ? rest : rest.slice(0, slash)
    const path = slash < 0 ? '' : rest.slice(slash)
    const ssh = scheme === 'ssh' || scheme === 'git+ssh'
    if (scheme !== 'http' && scheme !== 'https' && !ssh) return { addr: EMPTY, isAddress: true }
    const userinfo = authorityUserinfo(rest)
    const at = authority.lastIndexOf('@')
    if (at >= 0) {
      if (!ssh || userinfo.includes(':')) return { addr: { ...EMPTY, ssh, credentials: true }, isAddress: true }
      authority = authority.slice(at + 1)
    }
    const a = splitAuthority(authority)
    if (!a.valid) return { addr: { ...EMPTY, ssh }, isAddress: true }
    const port = a.port === '' && scheme === 'http' ? '80' : a.port === '' && scheme === 'https' ? '443' : a.port
    return { addr: { host: a.host, port, path, ssh, credentials: false }, isAddress: true }
  }
  if (input.toLowerCase().startsWith('file:')) return { addr: EMPTY, isAddress: true }
  const m = SCP_LIKE.exec(input)
  if (!m) return { addr: EMPTY, isAddress: false }
  const user = m[1] ?? ''
  const authority = m[2]!
  const path = m[3]!
  // 冒号后首段全是数字（后面还有路径）：漏写协议的「主机:端口/路径」
  const slash = path.indexOf('/')
  if (slash >= 0 && portDigits(path.slice(0, slash))) {
    if (user !== '') return { addr: { ...EMPTY, credentials: true }, isAddress: true }
    const a = splitAuthority(`${authority}:${path.slice(0, slash)}`)
    if (!a.valid) return { addr: EMPTY, isAddress: true }
    return { addr: { host: a.host, port: a.port, path: `/${path.slice(slash + 1)}`, ssh: false, credentials: false }, isAddress: true }
  }
  if (user.includes(':')) return { addr: { ...EMPTY, ssh: true, credentials: true }, isAddress: true }
  const a = splitAuthority(authority)
  if (!a.valid) return { addr: { ...EMPTY, ssh: true }, isAddress: true }
  return { addr: { host: a.host, port: '', path: `/${path}`, ssh: true, credentials: false }, isAddress: true }
}

/** 供 displayName 复用的凭据判断：http / https 地址里任何 userinfo；ssh / scp 形的 user:pass@；漏写协议带账号的。 */
export function carriesRepoCredentials(input: string): boolean {
  return splitAddress(input.trim()).addr.credentials
}

function validSegments(path: string, serviceType: string): boolean {
  if (chars(path) > 256) return false
  const parts = path.split('/')
  if (serviceType === 'gitea') {
    if (parts.length !== 2) return false
  } else if (serviceType === 'gitlab') {
    if (parts.length < 2 || parts.length > 32) return false
  } else return false
  return parts.every((p) => p !== '' && p !== '.' && p !== '..' && chars(p) <= 128 && !p.endsWith('.git') && !BAD_SEGMENT.test(p))
}

/**
 * 把用户填的仓库路径或克隆地址解析成该 Git 服务上的仓库路径（Go kit/gitremote.RepoPathFor 的镜像）。
 * serviceType: gitea | gitlab；serviceBaseURL: 服务登记的基础地址（可带基础路径）。
 * 失败时 sshForm = true 表示失败发生在 ssh / scp 形地址上（界面据此换一句提示）。
 */
export function repoPathFor(
  input: string,
  serviceType: 'gitea' | 'gitlab',
  serviceBaseURL: string,
): { path: string } | { problem: RepoPathProblem; sshForm: boolean } {
  const text = input.trim()
  if (/[?#]/.test(text) || DRIVE_PATH.test(text)) return { problem: 'unrecognized', sshForm: false }
  const { addr, isAddress } = splitAddress(text)
  const base = splitAddress(serviceBaseURL.trim()).addr
  const fail = (problem: RepoPathProblem) => ({ problem, sshForm: addr.ssh })
  let path = text
  if (isAddress) {
    if (addr.credentials) return fail('credentials')
    if (addr.host === '') return fail('unrecognized')
    if (addr.host !== base.host || (!addr.ssh && addr.port !== base.port)) return fail('other_service')
    // 服务的基础路径必须按整段作为地址路径的前缀（/gitlab 不匹配 /gitlab2/…）
    const prefix = base.path.replace(/\/+$/, '')
    if (prefix !== '' && addr.path !== prefix && !addr.path.startsWith(`${prefix}/`)) return fail('other_service')
    path = addr.path.slice(prefix.length)
  } else {
    // 裸路径首段（去掉端口后）就是服务主机名：漏写协议的 `git.x.com/org/repo`，不当成组名。
    const head = path.replace(/^\/+/, '').split('/')[0]!
    const first = splitAuthority(head)
    if (first.host !== '' && first.host === base.host) return fail('unrecognized')
  }
  path = path.replace(/^\/+|\/+$/g, '')
  if (path.endsWith('.git')) path = path.slice(0, -4)
  return validSegments(path, serviceType) ? { path } : fail('path_shape')
}
