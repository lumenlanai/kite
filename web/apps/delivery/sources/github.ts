// GitHub：候选与正式版的标签、发布时间、合并请求、安装包。
import { size, stamp, versionIn, fits } from '../texts'
import type { DeliveryPackage, DeliveryPull } from '../types'
import { pages, read, type Caller } from './kite'

const at = (repo: string) => { const [owner, name] = repo.split('/'); return { owner, repo: name } }
export const releasePage = (repo: string, tag: string) => `https://github.com/${repo.split('/').map(encodeURIComponent).join('/')}/releases/tag/${encodeURIComponent(tag)}`
const paged = <T>(app: Caller, tool: string, args: Record<string, unknown>, limit: number, max: number) =>
  pages((offset, n) => read<T[]>(app, tool, { ...args, perPage: n, page: Math.floor(offset / n) + 1 }), limit, max)

export interface Tag { name: string; commit: string }
export const tags = async (app: Caller, repo: string): Promise<Tag[]> => (await read<{ name: string; sha: string }[]>(app, 'github_list_tags', { ...at(repo), perPage: 100 })).map((x) => ({ name: x.name, commit: x.sha }))

export interface Release { tag: string; version: string; at: string; /** 正式版 */ final: boolean }
interface RawRelease { tag_name: string; published_at?: string; draft?: boolean; prerelease?: boolean }
/** 有发布页的版本，次序不保证；all 为假时只取最近的一页。 */
export async function releases(app: Caller, repo: string, pattern: string, candidates: string, all: boolean): Promise<Release[]> {
  const raw = await paged<RawRelease>(app, 'github_list_releases', { ...at(repo), fields: ['tag_name', 'published_at', 'draft', 'prerelease'] }, 64, all ? 512 : 64)
  return raw.filter((r) => !r.draft && r.published_at && versionIn(r.tag_name))
    .map((r) => ({ tag: r.tag_name, version: versionIn(r.tag_name), at: r.published_at!, final: !r.prerelease && fits(r.tag_name, pattern) && !fits(r.tag_name, candidates) }))
}
/** 候选的序号：名字里最后一个数。 */
export const nth = (name: string) => Number(name.match(/(\d+)\D*$/)?.[1] ?? 0)
/** 这一版序号最大的候选。 */
export function candidateOf(list: Tag[], pattern: string, version: string): Tag | undefined {
  return list.filter((x) => fits(x.name, pattern) && versionIn(x.name) === version).sort((a, b) => nth(b.name) - nth(a.name))[0]
}

export type Pull = DeliveryPull & { number: number }
interface RawPull { number: number; title: string; state: string; draft?: boolean; merged_at?: string | null; html_url: string; updated_at: string }
/** 合并到开发分支的；没写开发分支就是仓库里最近的。 */
export async function pulls(app: Caller, repo: string, base?: string): Promise<Pull[]> {
  const raw = await paged<RawPull>(app, 'github_list_pull_requests', { ...at(repo), base, state: 'all', fields: ['number', 'title', 'state', 'draft', 'merged_at', 'html_url', 'updated_at'] }, 32, 160)
  return raw.map((p) => ({
    id: String(p.number), number: p.number, title: { zh: p.title, en: p.title }, state: p.merged_at ? 'merged' : p.state === 'closed' ? 'closed' : p.draft ? 'draft' : 'open',
    at: stamp(p.updated_at), covers: [], url: p.html_url,
  }))
}
/** 一个发布页下的安装包。 */
export async function packages(app: Caller, repo: string, tag: string): Promise<DeliveryPackage[]> {
  const { assets } = await read<{ assets?: { id: number; name: string; size: number; browser_download_url: string }[] }>(app, 'github_get_release_by_tag', { ...at(repo), tag })
  return (assets ?? []).map((a) => ({ id: String(a.id), name: a.name, size: size(a.size), url: a.browser_download_url }))
}
