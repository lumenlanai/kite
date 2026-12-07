# GitHub 看板和检查状态样本

- 来源：使用 GitHub CLI、REST API 从同一个实际 PR 和提交读取 PR 状态、提交对照以及 Actions 运行和作业。
- 处理：裁剪未消费的账号和应用字段，将提交号与作业编号替换成可关联的样例值。
- 用途：`internal/relay` 的看板投影测试核对检查状态、提交是否进入批次以及回退检查的识别。
- 重录：在同一提交上分别用 `gh pr view` 和 `gh run list --commit <sha>` 获取期望，再获取 PR、提交、对照和 Actions 响应。统一裁剪和替换关联标识。
