import { expect, it } from 'vitest'
import cases from '../../../kit/gitremote/testdata/repo_path_cases.json'
import { carriesRepoCredentials, repoPathFor } from './gitRepoPath'

interface Case { input: string; type: 'gitea' | 'gitlab'; base: string; path?: string; problem?: string; sshForm?: boolean }

// 与 Go TestRepoPathForCases 读同一张用例表：两端对同一输入必须给出同一结论（含失败原因与 ssh 形标记）。
it('repoPathFor 与 Go RepoPathFor 对同一张用例表给出同一结论', () => {
  expect((cases as unknown as Case[]).length).toBeGreaterThan(20)
  for (const c of cases as unknown as Case[]) {
    const got = repoPathFor(c.input, c.type, c.base)
    const want = c.problem ? { problem: c.problem, sshForm: c.sshForm ?? false } : { path: c.path }
    expect(got, `${c.input} @ ${c.base}`).toEqual(want)
  }
  // displayName 复用的凭据判断：地址里的账号 / 令牌算，裸路径与带用户名的 ssh 地址不算。
  expect(carriesRepoCredentials('https://tok@h/a/b')).toBe(true)
  expect(carriesRepoCredentials('ssh://u:p@h/a/b')).toBe(true)
  expect(carriesRepoCredentials('git@h:a/b.git')).toBe(false)
  expect(carriesRepoCredentials('a/b')).toBe(false)
})
