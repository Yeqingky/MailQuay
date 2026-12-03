# Changelog

## 未发布

### 变更

- 阅读器新增账号内会话视图: 同一 thread 的回复和已发送副本按写入时间堆叠, 当前消息展开正文, 其他消息显示摘要行并可点击切换; 同一邮件的多文件夹副本只显示一条.
- 会话归并改为按 `References`/`In-Reply-To` 链查找父消息, 并合并引用同一 Message-ID 的兄弟消息和晚到的父消息; 本地已发送副本入库时加入原会话; 启动时按引用链重建一次历史会话, 重复运行幂等.
- `GET /threads/{id}` 按 `dedupe_key` 去重多文件夹副本, 优先返回已发送和收件箱副本.
- 会话归并的引用查找改为规范化 Message-ID 索引, 首次同步不再随账号邮件数量增加而重复扫描整表.
- IMAP 连接改为每账号硬上限 5 条: 一条常驻 IDLE 监听连接, 其余工作连接按需新建并复用; 移除每账号连接数设置和每服务器连接数上限, 保留同主机连接尝试间隔和同步并发限制.
- SMTP 发信改为每账号复用一个连接: 同账号发送串行, 不同账号并行; outbox 每次每账号只领取一条, 复用前发 `NOOP`, 事务失败后发 `RSET`, 空闲 5 分钟或发送 100 封后重建连接.
- "搜索索引"设置页新增"重建索引", 调用 `POST /search/reindex` 启动后台重建并返回 `search_index` 任务; 重建与增量索引写入串行, 进度显示在任务中心, 已有重建运行时返回 `409`.
- 登录成功后, 浏览器通知权限未授予时右下角显示通知警告卡片; 权限为 `default` 时提供"启用通知", `denied` 时不显示启用入口; 点击"启用通知"或"忽略"后卡片立即关闭, 授权成功或失败通过右下角通知提示反馈; "忽略"永久不再显示, 关闭只隐藏到下次登录; 普通页面访问和刷新不触发.
- 顶栏搜索改为在内容区顶部展开筛选面板, 再次点击收起; 移除 `/search` 路由和文件夹筛选条件, 搜索范围跟随当前页面: 全局视图搜索全部邮件并可再按账号筛选, 账号文件夹只搜索该账号和文件夹.
- SSE 事件流和日志流的心跳间隔从 15 秒改为 5 秒.
- 前端引入 Motion: 通知堆叠改为 layout 和 presence 动画, 设置与写邮件浮层使用 spring 入场和退出动画, 阅读器切换淡入, 任务进度条改为 spring 过渡; 统一遵循 `prefers-reduced-motion`.
- 运行日志改为 SSE 推送: 新增 `GET /logs/stream`, 按 `<generation>-<entryId>` 游标增量发送日志批次, 重连用 `Last-Event-ID` 或 `after` 补发, 缓冲区清空或游标被覆盖时先发 `reset` 事件再重放保留窗口.
- `GET /logs` 返回值增加 `cursor`, 作为日志流的起始游标.
- 任务中心日志标签不再每 1.5 秒轮询, 改为打开时取一次快照并保持日志流; 连续失败 3 次后显示重连提示.
- `/api/v1/logs/stream` 与 `/api/v1/logs` 一样不记录请求日志.
- 批量同步不再逐封推送 `message.new`: 首次同步, UIDVALIDITY 重置或一次新增超过 50 封时改为每秒最多一条 `mailbox.updated` 进度事件, 同步结束, 失败或取消时补发最终事件.
- `message.new` 附带列表行所需的轻量摘要 (不含正文和附件), IDLE 与增量新邮件可直接插入列表.
- 前端不再按事件逐封请求 `GET /messages/{id}`: 缺摘要时合并为一次列表刷新, SSE 引发的缓存失效按 1-1.5 秒窗口合并, 页面重新可见时校准计数和任务.
- 发布工作流只在标签触发; push/PR 只运行浏览器 e2e, 不再运行后端和前端构建 CI.
- Release 只发布含前端的 `mailquay` 二进制包和 Docker 镜像, 不再发布 `mailquay-core` 与 `-core` 镜像.
- 新增 `gitea-mirror` 工作流, 每次 push 和手动触发时通过 `GITEA_ACCESS_TOKEN` 将全部分支和标签镜像到 `https://git.ovh.im/yeqing/MailQuay`.
- 新增 Playwright 浏览器 e2e: `scripts/e2e-server.sh` 重建测试库并启动 full 构建, 覆盖 owner 初始化, 登录, 导航, 任务中心, 搜索, 设置和主题; 新增 push/PR `e2e` 工作流.
- GitHub Actions 升级到 Node 24 版本: `checkout@v5`, `setup-go@v6`, `setup-node@v5`, `upload-artifact@v6`, `download-artifact@v7`, Docker actions v4/v7.
- 新增浏览器桌面通知: 设置页可按浏览器开启, 页面不可见时对未读新邮件发送系统通知, 点击聚焦并打开对应文件夹; 标题和 App Badge 显示未读总数.
- 新增 Web Push 后台通知: Service Worker, VAPID 密钥, `push_subscriptions` 表和订阅 API; 关闭标签页或浏览器后仍可收到未读新邮件提醒.
- 通知设置新增提示音开关; 页面回退使用 Web Audio, Web Push 通过订阅的 `sound` 字段控制 `silent`.
- 设置中仅存于本地浏览器存储的选项 (桌面通知, 提示音) 在标题右侧显示 `(local)` 标记, 云端同步的选项不显示.
- 全局圆角基准从 10px 调整为 6px, `--radius` 为 6px, sm/md/lg/xl 依次为 2/4/6/10px.
- 偏好设置新增"自动加载远程图片"开关, 默认关闭, 仅保存在本地浏览器存储; 开启后阅读器不再按发件人阻止远程图片, 外链样式和背景图片.
- 网络头像改为单一后端接口: 前端只传 `email` 和 `size`, 后端按 Gravatar, BIMI, 发信域名 favicon 顺序解析并直接返回图片; 响应增加 `ETag` 并支持 `If-None-Match` 返回 304, 保留 `Cache-Control: private, max-age=86400`; 总开关和来源子开关从偏好移至"网络与访问".
- 新增"搜索索引"设置页, 位于"网络与访问"下方; 顶部显示驱动, 索引版本和已索引数量, 搜索并发, 索引批大小和自动调整从"性能与并发"移入该页; 新增 `GET /search/index` 返回索引状态.

### 修复

- 首次同步等批量拉取期间, 浏览器按邮件数量发起详情请求导致请求风暴和连接失败.
- 开发栈 Compose 的数据目录挂载改为仓库内的 `./data/dev` 和 `./pg_data`, 与生产栈和文档一致.
- 通过 `frontend/pnpm-workspace.yaml` 将 ESLint 依赖的 minimatch 10.x 覆盖为 11.0.1, 修复 GHSA-g3hv-75wg-m249 安全告警.

## v0.1.1 - 2026-10-28

### 变更

- Compose 容器名固定: 两套文件都使用 `mailquay` (应用) 和 `mailquay-sql` (数据库); 连接串改用容器名.
- 生产镜像标签改用 `MAILQUAY_IMAGE_TAG`, 避免与开发栈的 `MAILQUAY_VERSION` 混用.
- 开发栈参数从 `.env` 读取, compose 用 `${VAR:-默认值}` 提供回退: `POSTGRES_USER`, `POSTGRES_PASSWORD` 和 `POSTGRES_DB` 默认都是 `mailquay`, 端口默认只绑定 `127.0.0.1:8080`, 只有 `MAILQUAY_SECRET_KEY` 必填; 连接串在 compose 内拼接.
- PostgreSQL 密码开发默认值由 `mailquay-dev` 改为 `mailquay`; 已有开发数据库需执行 `ALTER USER mailquay WITH PASSWORD 'mailquay'`.
- `MAILQUAY_DATABASE_URL` 不再写入 `.env`, 由 compose 用容器名和 `POSTGRES_*`, `MAILQUAY_DB_NAME` 拼接; `scripts/new-database.sh` 仍通过改写 `MAILQUAY_DB_NAME` 切换库.

### 修复

- 容器内运行用户由自动分配的 `100:101` 固定为 `101:101`, 与数据目录属主一致; 已有数据目录升级前执行 `chown -R 101:101 ./data`.

## v0.1.0 - 2026-10-28

首个正式版本. 数据库 schema 以 `00001_init.sql` 为基线, 不包含预发布阶段的兼容迁移.

### 新增

- 单用户自托管 Web 邮件客户端, 多邮箱账号, 跨账号统一收件箱, 未读, 已发送, 草稿, 已删除, 已标记和本地归档视图.
- IMAP 初次与增量同步, IDLE 实时收信和周期轮询; POP3 兼容模式提供单个虚拟收件箱, UIDL 跟踪和本地标志.
- SMTP 发信, 回复, 转发, 草稿, 附件, 定时发送和可重试发件队列; 每账号可配置默认发信名称和 Reply-To.
- 本地标记与本地归档保存完整正文和附件, 不受远端删除或账号删除影响.
- Bleve 内嵌全文搜索, 支持 CJK 分析器, 组合筛选和 IMAP 服务端搜索回退.
- SSE 实时事件, 任务中心, 运行日志查看和同步错误提示.
- 居中浮层设置, 账号引导添加, 服务器自动发现, eM Client 导入和 OAuth2/XOAUTH2 授权.
- 凭据加密存储, HTML 邮件 allowlist 清洗与 sandbox iframe, 远程图片默认阻止, CSRF, 登录限流, CSP 和 HSTS.
- 两种构建形态: `mailquay` 内嵌前端, `mailquay-core` 仅 API; 多平台二进制, 多架构镜像和生产 Compose 栈.

### 变更

- 数据库迁移合并为单一 `00001_init.sql` 基线, 移除 v0.1.0 之前的增量迁移和数据回填脚本.
- `MAILQUAY_SETUP_TOKEN` 长度校验移到配置加载阶段, 设置后始终要求至少 16 字符.
- README 的状态, 功能列表和技术说明按首个正式版本更新.
