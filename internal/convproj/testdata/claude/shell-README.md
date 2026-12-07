# 用户 `!命令` 的真实记录夹具

全部取自本机真实的 Claude Code 原生记录，只去掉身份类字段（cwd / gitBranch / sessionId / userType / entrypoint / slug / requestId）和思考块的签名；
保留原生正文结构、时间与 parentUuid，命令里的账号目录已等字节脱敏。

| 文件 | 来源 | 内容 |
|---|---|---|
| shell-kill.jsonl | Claude 2.1.318，2026-11-04，`kill 2551014` | 命令记录 + 输出记录（无输出占位 `(Bash completed with no output)`） |
| shell-sudo.jsonl | Claude 2.1.322，2026-11-13，`sudo …` | 命令 + 带 stderr 的输出 + 智能体随后的回复 + `turn_duration` 收尾（整轮） |
| shell-exit-cwd.jsonl | Claude 2.1.327，2026-11-18，命令带 `echo exit=$?` | 输出里有 Claude 自己追加的 `Shell cwd was reset to …` |
| shell-interrupted.jsonl | 命令记录取自 shell-kill；中断记录取自 e3-resume-ask.jsonl 里真实的 `[Request interrupted by user for tool use]`，改了 parentUuid 与时间接在命令后面 | **拼接样本**：本机没有「命令运行中按 Esc」留下的真实记录（Esc 不留任何记录，命令那一轮是靠后面的中断记录收尾的），所以这一例只验「命令还在跑时本轮被中断 → interrupted」这一条投影规则，不证明 Claude 在这个场景下一定写出这条记录 |

Codex 的用户命令夹具在 `../codex/shell-user-*.jsonl`：Codex 0.170（pwd，成功）、0.164（seq 1 120，输出长）、0.155（被中止，exit_code -1），session_meta 只留最小字段。
