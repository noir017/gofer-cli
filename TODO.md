# TODO

- [ ] **发布新版本（v0.1.2 / v0.2.0）**：打 tag 发布 `v0.1.1` 后合入的 `[forwards]` 转发映射与 `*@domain` 通配路由。（出处：git log `v0.1.1..HEAD`）
- [ ] **优化 `otp`/`link`/`wait` 轮询同步与取消响应**：按 `--account` 仅同步目标账号，同步失败写 stderr 诊断，休眠监听 `ctx.Done()`。（出处：`internal/cli/cmd_watch.go:129,187,190,282,284,324`、`internal/client/client.go:158`）
- [ ] **增强 `doctor` 契约自检并更新兼容说明**：校验账号/文件夹 HTML 解析契约，复测新版 Gofer 并更新中英文 README 兼容版本。（出处：`internal/cli/cmd_misc.go:97-119`、`README.md:163`、`README.zh-CN.md:163`）
- [ ] **批量拉取邮件源码引入有界并发**：降低多封扫描耗时并保持结果有序。（出处：`internal/cli/cmd_watch.go:157-182`）
