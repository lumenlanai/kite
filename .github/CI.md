# CI 说明

`ci.yml` 由 `plan` 作业决定每个作业是跑、复用同一 tree 的已有结果，还是按改动范围关掉；`CI verdict` 汇总结论。规划与汇总逻辑在 `scripts/ci_reuse.py`，用例在 `scripts/ci_reuse_test.py`。

## 只跑一条用例

排查或验证某一个用例时，用 `only` 输入发起 workflow_dispatch。只放行对应的那一个作业、只跑那一条用例，其余作业一律跳过：

```sh
gh workflow run ci.yml --ref tmp/x -f only=go:./internal/relay:^TestFoo$
gh workflow run ci.yml --ref tmp/x -f only='web:src/views/ActionCenterView.drafts.test.ts:同机 SSH 终端归并并消除幽灵行'
```

- `go:<包>:<用例正则>`：在带 MySQL 和 Redis 的 Go 作业里执行 `go test -race -count=1 -v -run <用例正则> <包>`，包写成 `./` 开头的相对路径。
- `web:<测试文件>:<用例名>`：在网页作业里执行 `vitest run <测试文件> -t <用例名>`，测试文件相对 `web/`。
- 没有匹配到任何用例算失败，不会空跑变绿；格式不对时 `plan` 直接报错。
- 这类运行在汇总里记为 `ctx=only`，不算整套通过，也不会被之后的运行当作可复用的结果。
- 不带 `only` 时行为不变：整套运行，可复用同一 tree 的已有结果；加 `-f force=true` 不复用。

## 按改动范围放行作业

`scripts/ci_paths.json` 写明每类路径放行哪些作业，用于 PR 到 release 分支，以及带 `base` 输入的
workflow_dispatch（例：`gh workflow run ci.yml --ref tmp/x -f base=release/v1.2.3`）。PR 到 main、版本标签、
不带 `base` 的 dispatch 一律全量；`only` 优先于分类表。任何一条规则都没命中的路径会让整轮全量。改
`ci.yml` 只放行作业块有变化的作业，改到 `jobs:` 之外则全量。guards 每轮都跑，负责 workflow 自检
（actionlint、规划脚本与分类表的用例）。

## Go 测试分片

四个 Go 分片按 `scripts/ci_go_timings.json` 的实测耗时做 LPT 均衡：整包一路，`split` 里的大包（relay、
daemon）按顶层用例各成一路，片内各路并发运行。没登记的包或用例按默认耗时放进最轻的片。分片日志末尾
的「Go timings」分组记着本轮每个单元的耗时；耗时表过时了，取一轮全量三个分片的日志重新生成：

```
python3 -I scripts/ci_go_shards.py regen shard1.log shard2.log shard3.log
```

guards 会核对耗时表里登记的包和用例仍然存在。
