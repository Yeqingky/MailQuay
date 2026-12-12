# MailQuay 收发邮件工作交接

2026-12-13 暂停于 `main` 的 `34de1c3`。第 20 项已收尾，问题目录已删除，中英文 README 本地链接已检查。等待用户调整上下文后再继续。后续每个独立修复先复现、再修复和验证，分别提交。

## 本轮完成

- SMTP 复用前探活、按响应码分类、按空闲槽领取任务、记录 DATA 提交阶段并在中断后对账。相关提交从 `2159f17` 到 `9f01d30`。
- IMAP 修复 UID 进度和缺口恢复，按批写入信封和索引任务，优化标志查询、主机限流和设置读取。正文预取队列持久化，前台阅读优先，相同请求合并，按 MIME 分段拉取正文及内嵌图片。相关提交从 `79f14b4` 到 `0e29d62`。
- 写信默认新窗口。自动保存保留请求期间的新输入，已保存草稿可换账号，入队校验发件账号及版本，纯文本回复保留引用。见 `c9b492f`、`54ad3eb`、`0a3805a`、`e39908d`。
- 按用户最终决定，草稿编辑保存在 MailQuay 后端。`local` 只用本地，`pull` 可读取远端草稿。`73926a6` 移除上传并将原 `mirror` 转为 `pull`。
- `3d70f3d` 调整已发送副本。`auto` 对已知自动存档的 SMTP 主机交由服务商保存，其余等待 2 秒后查 Sent 中的 Message-ID，缺失时补存。`append` 立即查重后补存，`none` 跳过写入。
- 已处理保留邮件取消标记确认、失败下载重试和 OAuth 应用导航。其余产品决策见 `docs/architecture.md` 和 `docs/project-structure.md`。

## 按现有实现确定的范围，供复核

- 13 采用本地 Bleve 搜索，正文拉取并索引后才可搜索。远端 SEARCH 兜底待产品确认。
- 19 以十万封为容量目标。协议保护上限 256 MiB，默认附件限制 25 MiB，默认后台预取限制 2 MiB。容量目标尚待压测。
- 20 保留浏览器通知和 Web Push、移动端分视图及现有基础快捷键。暂缓历史收件人自动完成、通讯录、邮件规则、端到端加密和自定义快捷键。
- 仓库 AGENTS.md 仍描述默认浮层和草稿镜像。继续工作时以用户明确的新窗口和本地草稿要求为准。

## 恢复后优先验证

- [ ] 用独立 PostgreSQL 库验证迁移 00005 至 00009 的升级、回滚和再次升级，复跑收发模块竞态及集成测试。
- [ ] 用 full 构建和 Playwright 检查新窗口、跨窗口重复打开、慢保存期间继续输入、关闭后恢复、切换账号及发送。手动编辑的 Reply-To 目前随账号切换重置为新账号默认值，需复核预期。
- [ ] 对 `internal/compose/service.go` 增加并发编辑、立即发送和后台领取的数据库测试，检查草稿和 outbox 锁顺序。覆盖 SMTP 最终响应丢失及 `copy_failed` 独立补存，确保补存不会重新投递。
- [ ] 用模拟服务覆盖保存副本延迟超过 2 秒、改写 Message-ID、关闭服务商自动保存等情况。这些情形仍可能重复或缺失副本。QQ、163 实际账号行为尚未验证。
- [ ] 补测 `internal/imapclient/parts.go` 的嵌套 MIME、特殊编码、缺失 BODYSTRUCTURE、附件大小和缓存回收。复核 `internal/sync/prefetch.go` 的失败重试、标记任务最终状态、跨文件夹保留副本及删除账号后的清理。
- [ ] 做十万封压测，记录吞吐、内存、数据库等待和前台阅读延迟，再评估 SMTP 全局并发 4 是否需要配置、正文默认并发 2 是否需要提高。

## 已跑验证与复跑入口

分阶段通过 Go 定向竞态、临时 PostgreSQL 集成、模拟邮件服务、前端组件测试和类型检查。最近一次工作区与写信组件共 13 项通过。完整浏览器流程、迁移回滚和容量测试仍待执行。

在仓库根目录执行以下命令。集成测试会重建 schema，`MAILQUAY_TEST_DATABASE_URL` 只能指向独立的一次性测试库。

```sh
go test -race ./internal/sync ./internal/compose ./internal/smtpclient ./internal/mailsession ./internal/imapclient ./internal/pop3client
go test -race -tags=integration ./internal/sync ./internal/compose ./test/integration -run 'TestIMAP|TestPOP3|TestOutbox|TestClaimDue'
pnpm --dir frontend typecheck
pnpm --dir frontend test --run MessagesWorkspace.test.tsx src/features/compose
```

浏览器验证按 `docs/development.md` 配置专用 e2e 测试库，通过 `scripts/e2e-server.sh` 构建和启动。
