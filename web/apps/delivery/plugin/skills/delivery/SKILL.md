---
name: delivery
description: 看清一版产品走到哪一步、谁在做、验收怎样，并按步骤把它从里程碑推到发布。用「产品交付」干活前先读。
---

# 产品交付使用规范

一版产品走四段：规划、开发、验收、发布。走到哪一步不另外记录，每次按知更、巡枝、代码仓和应用数据里的现状现算。智能体和界面读的是同一份数据，按同一张步骤表。

三条底线：

1. **智能体不能确认验收方案，不能复核，不能给出验收结论。** 这三件事由用户本人在巡枝做。
2. **读不到就说读不到。** 判断下一步要用的来源（知更、巡枝；没有手填候选时还有 GitHub）读不到时，说明是哪一个，不推断下一步。
3. **发布由用户做。**

## 1. 开始

1. `kite_get_app_data`（`app: "delivery"`）读产品设置：`products` 是数组，每项 `id`、`name`、`robinProjectId`、`flickerProject`、`repo`、`branchPattern`、`candidatePattern`、`releasePattern`、`environmentUrl`。`round:<产品 id>:<版本>` 存这一版的 `candidate`、`commit`、`build`、`fixFirst`。
2. 版本写成三段，如 `v0.3.0`；知更里程碑以名称开头的版本号认。
3. 看哪一版：最新正式版还停在 `reflow`、`blocked` 或 `mismatch` 就看它；否则看没关闭、没放弃、版本号比最新正式版大的最小一版；都没有就看最新正式版。用户指定了版本就按用户的。
4. 写设置用 `kite_set_app_data`：`key`、`value`，带上读到的版本号 `expectedVersion`。版本不符就重读再写。

## 2. 几个事实怎么取

- **里程碑与要求**：`robin_list_milestones`、`robin_get_milestone` 的 `closeCriteria[]`。`met` 或带 `handoff` 的算不用再做。
- **方案**：`flicker_get_briefing` 只给项目里最新一版；它的 `version` 不是正在看的这一版时，当作还没有方案和轮次。`plans.draft.state` 为 `pending_confirmation` 是等确认；否则有 `plans.effective` 是有效；否则草稿对应的 `latestConfirmation` 被拒或过期是被拒；其余是没有方案。
- **代码仓**：产品写了 `repo` 且 GitHub 插件能读，才算看得到。
- **当前候选**：`github_list_tags` 里合 `candidatePattern`（默认 `v*-rc*`）、序号最大的这一版标签，和 `round:` 里手填的那个，取序号大的；看不到代码仓时只有手填的。
- **已发布**：`github_list_releases` 里有这一版的正式版（合 `releasePattern`，默认 `v*`，不是草稿、预发布或候选）；或知更里这一版的里程碑已关闭。
- **当前轮**：`flicker_get_round` 读到的那一轮，构建标识等于当前候选的 `build`（没写 `build` 时，提交或构建标识等于候选提交）。方案在开轮后改过的（`plan.basisChanged`，或结束原因是 `plan_superseded`）不算。
- **最近一轮**：这一版最后开的一轮。
- **挡发布**：结论不通过，并且 `redlineBreached` 为真，或用户对这一轮选了先修好再发（`fixFirst` 等于轮次编号）。
- **没过的条目**：结论里 `failedItems` 与 `breachedItems` 合在一起，都是条目编号 `itemId`。
- **已经记到知更**：当前里程碑下有来处为 `xunzhi`、没丢弃、`ref` 里同时写着这一轮编号和条目编号的计划条目；或已经有目标里写着这一轮链接的修复里程碑。

轮次链接写作 `https://flickerapp.lumenlan.com/projects/<巡枝项目>/runs/<轮次编号>`。

## 3. 步骤表

从第一行往下看，取第一条成立的，只看现在的事实。

<!-- steps:begin -->
| 次序 | 步骤 | 情形 | 段 | 什么时候 | 谁做 | 做什么 |
|---|---|---|---|---|---|---|
| 1 | `setup` | `setup` | 规划 | 产品还没有选定里程碑项目和验收项目 | 用户 | 请用户选定两个项目，写进产品设置 |
| 2 | `commit_mismatch` | `mismatch` | 验收 | 已发布，最近一轮验收的提交和正式版不同；或还没发布，当前轮的提交和当前候选不同（两边提交都知道才比较） | 智能体 | 说明通过验收的不是这一份，用实际这一份的提交和新的构建标识重开一轮 |
| 3 | `reflow` | `reflow` | 发布 | 已发布，最近一轮没通过，还有没过的条目没记到知更 | 用户 | 预览修复里程碑，用户点头后建立 |
| 4 | `reflow` | `blocked` | 验收 | 还没发布，当前轮挡发布，还有没过的条目没记到知更 | 用户 | 预览要记的条目，用户点头后记进当前里程碑 |
| 5 | `done` | `done` | 发布 | 已发布 | — | 告诉用户这一版已发布；没有验收记录就照实说 |
| 6 | `plan` | `plan` | 规划 | 这一版没有里程碑，或里程碑里没有要求 | 智能体 | 起草里程碑和要求 |
| 7 | `develop` | `candidate` | 开发 | 没有候选版本，看不到代码仓，要求已全部达成或转交 | 智能体 | 写下候选版本、提交和构建标识 |
| 8 | `develop` | `develop` | 开发 | 没有候选版本 | 智能体 | 派开发对话做还没达成的要求，做完一条附证据确认一条 |
| 9 | `draft` | `sameSession` | 验收 | 没有有效方案（没有方案或方案被拒），同一个对话既开发又验收 | 智能体 | 另开一个没做过开发的对话来验收 |
| 10 | `draft` | `rejected` | 验收 | 方案被用户拒绝或确认过期 | 智能体 | 按用户的意思改方案，重新请求确认 |
| 11 | `draft` | `draft` | 验收 | 这一版没有有效方案 | 智能体 | 另开验收对话，起草方案并请用户确认 |
| 12 | `confirm` | `confirm` | 验收 | 方案在等用户确认 | 用户 | 请用户确认方案，然后停下等 |
| 13 | `supplement` | `supplement` | 验收 | 当前轮结论是「无法判断」 | 智能体 | 补齐材料，换一个构建标识重开一轮 |
| 14 | `fix` | `fix` | 开发 | 当前轮挡发布，没过的条目都已记到知更 | 智能体 | 派开发对话修复，出下一个候选版本 |
| 15 | `release` | `passed` | 发布 | 当前轮通过 | 用户 | 请用户发布 |
| 16 | `release` | `releasable` | 发布 | 当前轮没通过，但不挡发布 | 用户 | 列出没过的条目，请用户决定发布还是先修好再发 |
| 17 | `review` | `review` | 验收 | 当前轮的材料已交齐，还没有结论 | 用户 | 请用户到巡枝网页复核、定案，然后停下等 |
| 18 | `environment` | `environment` | 验收 | 产品设置里没有验收环境地址 | 智能体 | 取得验收环境地址，写进产品设置 |
| 19 | `verify` | `verify` | 验收 | 以上都不是 | 智能体 | 开一轮验收（已经开过就接着做），逐条交材料 |
<!-- steps:end -->

做完一步就重新读事实、重新查表。换了对话或隔了很久，也从读事实开始。

## 4. 编号对应

验收条目的编号用要求编号（如 `C3`）。一条要求拆成几条时写 `C3.1`、`C3.2`，编号里不用 `/`。不对应任何要求的另起编号。

对应时先比相等；没有相等的，取最长的「要求编号 + `.` 或 `/`」前缀。

## 5. 关联：让每条要求说得清是谁在做

关联表按版本一份，键是 `links:<产品 id>:<版本>`。只用增、删，不整份改写：`kite_set_app_data` 的 `links: {key, add, remove}`。

- **派出后立刻关联**。用 `kite_start_session` 开的对话，拿到编号就写 `add.sessions: [{id, roles, covers}]`：`roles` 是 `dev`、`accept`、`plan`，`covers` 是要求编号。
- 用行动开发时写 `add.actions: [{id, lanes: {成员任务键: [要求编号]}}]`，行动里的成员对话自动算入。
- 开出合并请求后补上 `add.pulls: [{repo, number, covers}]`。
- **验收对话不能有 `dev` 角色**。

`kite_get_linked_work`（`app: "delivery"`、`key`）看现状，`milestoneId` 给当前里程碑：

| `view` | 给什么 |
|---|---|
| `summary` | 在做、等人、停住、离线的个数，和要用户处理的事 |
| `sessions` | 每个对话的角色、要求编号、状态 |
| `covers` | 每条要求几个对话在做、几个在等、几个停了，和合并请求 |
| `cover`（带 `cover`） | 一条要求的对话、成员任务、合并请求和报告 |

看一个对话最近说了什么用 `kite_read_conversation`；行动里的报告用 `kite_list_action_files`、`kite_read_action_doc`。

一条要求要说清四件事：要求本身（知更）、谁在做（关联工作）、产出什么（合并请求、报告、`evidenceRef`）、验收怎样（`flicker_get_round` 里编号对应的条目；没开轮时用 `flicker_get_plan`）。

## 6. 总体与每条要求的状态

总体取第一个命中的：

| 总体 | 什么时候 |
|---|---|
| 读不到 | 判断当前步骤要用的来源有一个读不到 |
| 等你 | 有要用户处理的事；或这一步该智能体做，但没有对话在跑，也没有停住或离线的 |
| 已发布 | 步骤是 `done` |
| 卡住 | 有对话做到一半停住或电脑离线；有成员任务受阻；步骤是 `mismatch`、`supplement`；验收没通过且挡发布 |
| 顺利 | 以上都不是，且有对话在跑 |

要用户处理的依次是：当前这一步里该用户做的事；关联对话提出的待决事项和停下来等人的对话；关联行动里等用户的待办。

每条要求取第一个命中的：

| 状态 | 什么时候 |
|---|---|
| 已达成 | `met` 为真 |
| 已转交 | 带 `handoff` |
| 读不到 | 关联工作没读到 |
| 等你 | 对应的开发对话里有在等人的 |
| 在做 | 对应的开发对话里有在跑的 |
| 停下了 | 有对应的对话或已派出的成员任务，但没有一个在跑 |
| 没对应到对话 | 没有任何对应，而有开发对话没写明在做哪条 |
| 没开始 | 其余 |

只有知更的 `met` 算达成；对话停了不等于做完了。

## 7. 开发

用 `kite_start_session` 或行动派出开发对话，交代清楚版本和要求编号。一条要求的证据齐了，用 `robin_confirm_criterion` 附 `evidenceRef`（合并请求、CI 运行、报告位置）确认，只放引用。出了候选版本，看得到代码仓时打标签即可认出；看不到时写 `round:` 键的 `candidate`、`commit`（完整提交号）、`build`。

## 8. 验收

另开一个对话验收。开场给它：版本、候选提交与构建标识、要求的编号与原文、这一版改了什么（两个标签之间）、验收环境地址、本规范。**不给它开发对话的内容。**

它照这个次序做：`flicker_get_briefing` 看现状 → `flicker_open_version` → `flicker_draft_plan`（条目写成用户能观察到的结果；发布之后才能验的标 `post_release`）→ `flicker_request_plan_confirmation`，**停下等用户确认** → `flicker_start_round`（`buildDigest`、`sourceCommit`）→ `flicker_get_checklist` 领单 → 每份材料 `flicker_begin_upload`、上传、`flicker_commit_upload`、`flicker_submit_evidence` → `flicker_get_round` 看还差什么。材料交齐后**停下等用户复核、定案**。

质量红线要两名不同的复核者，起草前先问用户有没有第二名；没有就不标。

## 9. 没通过的条目记回知更

先把要写的内容列给用户看，用户点头才写。每条改写成开发能核实的事实，如「已修复：……；补上能复现它的自动化测试并通过，合入发布线」。「无法判断」的条目不记，走 `supplement`。

**挡发布**：记进当前里程碑，不建新里程碑。先用 `robin_list_plan_items` 按 `origin.ref` 查，只补缺的几条；每条用 `robin_draft_plan_item` 写 `title`、`acceptance`、`origin: {kind: "xunzhi", ref: "<轮次链接> <条目编号>"}`。

**不挡发布**：照常发布，发布后建一个修复里程碑。先用 `robin_list_milestones`（`query` 为轮次编号）查，有就用已有的；没有才用 `robin_draft_milestone`：名称如「v0.3.1 · 修复 v0.3.0 的问题」，版本号是刚发布版本第三段加 1（被占用就再加 1），`goal` 写轮次链接和逐条原文，`closeCriteria` 不超过 32 条，`parentMilestoneId` 是同一前两段的里程碑。

## 10. 必须等用户的事

- 选产品对应哪两个项目。
- 确认验收方案、复核、定案。
- 发布。
- 把没过的条目写进知更。
- 不挡发布时要不要先修好再发（选了就把轮次编号写进 `fixFirst`）。
- 关联对话提出的待决事项：用 `kite_list_decisions` 看，由用户答复。
