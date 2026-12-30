---
name: action-insights
description: 查看行动复盘、档案文件、行动动态与费用统计，修改派活分档，管理守则。用户要看历史复盘或花费、要改哪一档用哪个智能体和模型、要写或整理守则时先读。
---

# 行动使用规范

复盘与用量只读；派活分档和守则可以改。用户要看界面时，用 `kite_open_app` 传 `name: "action-insights"` 取地址交给用户。

## 改分档

1. 先用 `kite_get_dispatch_policy` 读现状，记下 `revision`。要换智能体、模型或深度时传 `includeOptions: true`，从 `machines[].agents[]` 里取可选值，`modelLabels` 是给人看的名字。
2. 用 `kite_update_dispatch_policy` 提交整份 `policy`（`tiers[]` 与 `defaultTier`）和 `expectedRevision`。没改的档原样带回，新的一档 `key` 留空；数组顺序就是显示顺序，最多 20 档。
3. 智能体改分档会请用户确认，用户同意后才生效。
4. 返回 `conflict` 表示期间被改过：重新读取，在最新内容上再改。返回 `tier_in_use` 表示还有行动在用这一档，按 `references` 告诉用户是哪些行动，不要绕开。

## 管守则

守则是用户的协作习惯，每条一句话，最多 20 条在用。只在用户明确定下习惯，或同一个纠正反复出现时才写。

1. 先用 `kite_list_rules` 读在用的守则，读完同场景的全部条目再动手，避免写重。补充说明不在列表里，带 `ruleId` 单取一条才有；已退役的用 `state: "retired"` 读。
2. 新建用 `kite_write_rule`：`oneLine` 最多 60 字，`scenes` 选 1–3 个，`sources` 至少一处。出处用 `kite_find_action` 找，不带 `query` 就列最近的，写成 `{"kind": "action", "id": …, "label": 代号}`。
3. 修改用 `kite_update_rule`，合并 2–5 条用 `kite_merge_rules`，退役用 `kite_retire_rule`，恢复用 `kite_restore_rule`。这几件都要带刚读到的 `version`：单条填 `expectedVersion`，合并填 `expectedVersions`。
4. 返回 `rule_conflict` 时看 `candidates`：说的是一件事就合并，写得不准就改写，确实不是一回事就在 `distinctFrom` 里写理由。
5. 返回 `rule_version_conflict` 时重新读取，在最新内容上再改。返回 `rule_limit_reached` 时先问用户合并或退役哪几条，不要自行腾位置。

## 工具与真实字段

### `kite_list_action_insights`

列出本人有代号的行动，按时间由新到旧分页。入参严格，未知字段会被拒绝：

- `state`：`ended`（默认，已结束，按结束时间排）或 `open`（进行中，按创建时间排）。
- `kind`：固定为 `codename`；其他值返回 `mcp_input_invalid`。
- `after`：上一页返回的 `nextAfter`；不要跨 `state` 复用。
- `limit`：默认 20，最大 50。

返回 `actions[]`，每项含 `actionId`、`codename`、`title`、`state`、`kind`、`createdAt`、`endedAt?`、`hasRetroDoc`、`memberCount`、`reworkCount`；还有下一页游标 `nextAfter?`。

### `kite_find_action`

按代号或关键词找行动。入参 `query` 和可选 `kind`（`codename` / `light` / `all`，默认 `codename`）。不带 `query` 时列出最近的行动，含进行中与已结束，`limit` 为 1–30、默认 10，每项只有 `id`、`codename`、`state`、`endedAt`。带 `query` 时返回 `actions[]`，每项含 `id`、`codename`、`title`、`state`、`brief`、`dossierRevision` 等头部字段，以及命中方式 `matchedBy`。

### `kite_get_action_retro_facts`

读取一条代号行动的结构化复盘事实。入参用 `actionId` 或 `codename`（二选一）。返回：

- `actionId`、`codename`、`createdAt`、`endedAt?`、`sessionCount`、`memberCount`；
- `members[]`（每个成员的会话与承载事实）和 `lanes[]`（每路含 `laneKey`、`reworkRounds`、`deliverables`、`reviews`）；
- `files[]`（档案文件目录，不带正文）、`decisions[]`；
- `ci[]`（每项含 `repo`、`scope`、`status`、`runs`、`failures`；`runs`/`failures` 为空表示未读取，不要推断“全部通过”）；
- `rules`、`toolFailures[]`、`toolFailuresStatus`；
- `costUsd`、`reportedCostUsd`、`estimatedCostUsd`、`priceEstimate`（`usd`、`priced`、`priceVersion`、`unpriced`）、`unpricedModels[]`；
- `notes[]`。

### `kite_get_usage_report`

跨行动看花费。入参：`from?`、`to?`（ISO 时间或日期；没有 `days` 参数）、`actionId?`、`codename?`、`groupBy?`（`action` / `lane` / `tier` / `role` / `agent` / `model` / `day`，最多 3 维）、`cursor?`、`limit?`（最大 200）。返回 `from`、`to`、`groupBy`、`priceVersion`、`actions`、`total`、`rows[]`、`nextCursor?`、`prices[]`、`notes[]`。`total` 与每行都有 `costUsd`、`reportedCostUsd`（上报费用）、`estimatedCostUsd`（补算估算）、`estimateUsd`（按当前价目全量重估）、`tokens`、`reasoningTokens`、`calls`、`turns`、`conversations`、`unpricedModels[]`、`cliUsd?`；行上还有 `group`、`model`、`modelLabel`、`providerLabel`、`priceTierLabel`。

### `kite_read_action_doc`

按固定版本分段读档案文本。入参用 `actionId` 或 `codename`，加 `path`、可选 `version`、`offset`、`limit`。单页最多 20000 字符，二进制文件返回 `doc_binary_unsupported`，文件不存在返回 `doc_not_found`，行动不存在或无权查看返回 `action_not_found`。返回 `path`、`version`、`text`、`offset`、`returned`、`totalRunes`、`truncated`、`nextOffset?`；继续读下一页时原样带回返回的 `version` 和 `nextOffset`。

### `kite_list_action_files`

按层或前缀列档案文件（不带正文）。入参用 `actionId` 或 `codename`，可选 `dir`、`after`、`prefix`、`kinds`、`limit`。返回 `files[]`（`path`、`name`、`bytes`、`version`、`updatedAt` 等）、传 `dir` 时的 `folders[]`（`name`、`path`、`count`、`bytes`）、`truncated`、`nextAfter?`、`dossier`。点开某个文件预览用界面或 `kite_open_app` 之外的宿主入口，不要用本工具读正文。

### `kite_list_action_log`

读行动动态（运行记录）。入参用 `actionId` 或 `codename`，可选 `after`（整数，0 表示从最早一条起）、`limit`（默认 30，最大 100）。返回 `items[]`（`id`、`kind`、`body`、`writer`、`refs`、`at`）、`nextAfter?`、`earlier?`。
