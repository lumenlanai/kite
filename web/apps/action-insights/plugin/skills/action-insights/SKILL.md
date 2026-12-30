---
name: action-insights
description: 只读查阅行动复盘原文、结构化复盘事实和跨行动费用统计。用户要看历史复盘、档案文件、行动动态或花费时先读。
---

# 行动洞察使用规范

行动洞察只读：它只列出、读取和统计，不改动任何行动、档案或配置。用户要看界面时，用 `kite_open_app` 传 `name: "action-insights"` 取地址交给用户。

## 工具与真实字段

### `kite_list_action_insights`

列出本人有代号的行动，按时间由新到旧分页。入参严格，未知字段会被拒绝：

- `state`：`ended`（默认，已结束，按结束时间排）或 `open`（进行中，按创建时间排）。
- `kind`：固定为 `codename`；其他值返回 `mcp_input_invalid`。
- `after`：上一页返回的 `nextAfter`；不要跨 `state` 复用。
- `limit`：默认 20，最大 50。

返回 `actions[]`，每项含 `actionId`、`codename`、`title`、`state`、`kind`、`createdAt`、`endedAt?`、`hasRetroDoc`、`memberCount`、`reworkCount`；还有下一页游标 `nextAfter?`。

### `kite_find_action`

按代号或关键词找行动。入参 `query`（必填）和可选 `kind`（`codename` / `light` / `all`，默认 `codename`）；返回 `actions[]`，每项含 `id`、`codename`、`title`、`state`、`brief`、`dossierRevision` 等头部字段，以及命中方式 `matchedBy`。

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

按固定版本分段读档案文本。入参用 `actionId` 或 `codename`，加 `path`、可选 `version`、`offset`、`limit`。行动洞察桥接单页最多 20000 字符，二进制文件返回 `doc_binary_unsupported`，文件不存在返回 `doc_not_found`，行动不存在或无权查看返回 `action_not_found`。返回 `path`、`version`、`text`、`offset`、`returned`、`totalRunes`、`truncated`、`nextOffset?`；继续读下一页时原样带回返回的 `version` 和 `nextOffset`。

### `kite_list_action_files`

按层或前缀列档案文件（不带正文）。入参用 `actionId` 或 `codename`，可选 `dir`、`after`、`prefix`、`kinds`、`limit`。返回 `files[]`（`path`、`name`、`bytes`、`version`、`updatedAt` 等）、传 `dir` 时的 `folders[]`（`name`、`path`、`count`、`bytes`）、`truncated`、`nextAfter?`、`dossier`。点开某个文件预览用界面或 `kite_open_app` 之外的宿主入口，不要用本工具读正文。

### `kite_list_action_log`

读行动动态（运行记录）。入参用 `actionId` 或 `codename`，可选 `after`（整数，0 表示从最早一条起）、`limit`（默认 30，最大 100）。返回 `items[]`（`id`、`kind`、`body`、`writer`、`refs`、`at`）、`nextAfter?`、`earlier?`。
