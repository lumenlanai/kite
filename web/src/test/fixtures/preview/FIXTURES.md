# 文件预览样本

- 来源：Office 文件取自 Apache POI 的文档、表格和演示文稿测试数据，版本为 a4e8640da7c3bb906efc6fa11914d1b80f3cc9dc，许可证为 Apache-2.0。其余文件为仓内构造样本。
- 处理：Office 文件保留原始字节。损坏变体由测试截断输入。日志与 CSV 覆盖 GBK、UTF-8 和按原文显示的单元格。
- 用途：`FilePreview.test.ts` 与文件预览端到端测试共同覆盖 Office、文本、代码、图片及 PDF。
- 重录：从注明的 Apache POI 版本复制相应 Office 样本；按现有编码与格式生成其余样本，并复核预览行为。
