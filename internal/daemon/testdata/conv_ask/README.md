# Claude Code question panel recordings

- Source: Claude Code 2.1.322, 2.1.327, 2.1.329, and 2.1.353. Recorded in isolated terminals with a local Messages stub, at sizes ranging from 50×43 to 176×38. The 2.1.353 fixtures cover the single-question page, three-question tabs with a wrapped question and Submit page, Type something else free-text entry, and answering through submission at 80×24 and 160×40. The single-question multi-select panel (checkbox rows, Submit row, `space to toggle` footer) is recorded at 80×24 and 160×40.
- Processing: The cuts retain the panel and navigation frames with original question and option shapes. Local account and project details were replaced.
- Used by: The question renderer and screen-reading tests cover multi-question review, wrapped footers, side-by-side previews, wrapped option labels, the 2.1.353 tab/Submit page shapes, and screen-driven answering.
- Re-recording: Record the review panel in both wide and narrow terminals. Step through questions, options, and submission with the native keys and save each rendered state.
- `claude-hook-permissionrequest-bash.json` 由录制样本改写，将 `AskUserQuestion` 的工具名和输入改成 `Bash` 与示例命令。
- `claude-hook-notification-permission-prompt.json` 由录制样本改写，沿用会话编号，按 `Notification` 的 `permission_prompt` 字段构造配套通知。
