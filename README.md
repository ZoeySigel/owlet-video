# Owlet Video

[![Test](https://github.com/ZoeySigel/owlet-video/actions/workflows/ci.yml/badge.svg)](https://github.com/ZoeySigel/owlet-video/actions/workflows/ci.yml)

Owlet Video 是一个前后端分离的视频社区，提供视频发布与播放、个性化推荐、关注动态、点赞收藏、评论、私信通知和管理员后台。前端采用 Next.js 与 React，后端使用 Go，配合 MySQL、Redis 和 RabbitMQ 完成内容存储、缓存与异步任务处理。

界面采用银白与电光蓝的 Y2K / Retro Internet 风格，支持桌面端视频网格、独立播放页和移动端导航。

[在线体验](https://owl-et.me) · [快速启动](#快速启动) · [开发与测试](#开发与测试) · [架构与升级指南](deploy/architecture.md)

## 功能

| 模块 | 能力 |
| --- | --- |
| 内容发现 | 为你推荐、时间线、热门、关注四种 Feed，支持话题浏览和游标分页 |
| 视频发布 | MP4 分片上传、断点续传、MD5 校验、自定义封面和话题标签 |
| 视频播放 | 独立播放页、横竖视频适配、链接分享、观看行为与播放质量上报 |
| 社区互动 | 点赞、收藏、评论、删除本人评论、关注与取消关注、查看喜欢与收藏的视频 |
| 用户主页 | 作品列表、个人简介、粉丝、关注与获赞统计 |
| 消息通知 | 用户私信、互动通知、未读计数、批量已读和 SSE 通知更新 |
| 账号管理 | 一次性邀请码注册、登录与会话刷新、头像与资料编辑、密码修改 |
| 管理后台 | 站点概况、账号与视频搜索、资料编辑、密码重置、账号停用恢复、视频下架恢复 |

访客可以浏览公开视频、用户主页和评论。推荐、关注动态、发布、互动及私信需要登录，管理后台仅向管理员开放。

## 实现特点

- **结合内容与行为的推荐**：使用标题与简介的 Hash-Ngram 内容向量，结合观看兴趣、热度和新鲜度排序，同时排除近期曝光并打散作者。
- **可恢复的视频上传**：以 5 MiB 分片上传文件，记录上传进度并校验 MD5，支持中断后继续上传。发布响应丢失时，浏览器用同一幂等键重试，找回已提交的视频。
- **异步处理与可靠发布**：视频发布和 Outbox 记录在同一 MySQL 事务提交。Worker 通过 RabbitMQ 处理关注分发和向量生成。点赞与收藏成功返回时，状态和计数已在 MySQL 提交。
- **缓存与依赖保护**：视频详情使用请求合并、重建锁和短期旧值兜底；登录、注册及互动入口提供限流，依赖调用设置超时。
- **账号与内容管理**：管理操作检查账号角色和状态；改名、重置密码或停用账号会撤销其会话，视频下架保留媒体和互动记录，便于恢复。

## 技术栈与架构

| 层级 | 技术 |
| --- | --- |
| 前端 | Next.js 16、React 19、TypeScript，静态导出 |
| 后端 | Go 1.24、Gin、GORM，REST API 与独立 Worker |
| 数据存储 | MySQL 8.4，保存账号、视频、互动、消息与观看事件 |
| 缓存 | Redis 7，用于 Feed、视频详情、热度、计数与通知分发 |
| 消息队列 | RabbitMQ 4，用于异步任务与事件消费 |
| 部署 | Docker Compose、Nginx、Caddy、systemd |
| 持续集成 | GitHub Actions，类型检查、测试、构建与手动生产发布 |

前端与 API 通过同一域名提供服务。Nginx 或 Caddy 托管静态页面和媒体文件，并将 `/api/` 请求转发至 Go API。API 直接访问 MySQL 和 Redis。只有 Worker 需要 RabbitMQ。队列暂停时，已提交的发布事件留在 Outbox，分发与向量生成相应延迟。

[router.go](backend/router.go) 统一注册路由和权限中间件，[core.go](backend/core.go) 负责业务服务装配。会话与账号状态通过一次联查确认。Redis 为关注流提供候选视频，MySQL 复核作者关系和可见性。索引过期、结果不足或读取失败时，关注流回到 MySQL 分页。

前端按页面管理请求生命周期。仅公开资源可复用短时缓存，账号切换会使旧请求失效。上传、互动等请求可携带 `X-Owlet-Viewer` 作为当前账号的前置条件。服务端从会话确认身份，账号不匹配时返回 HTTP 409 和 `viewer_changed`，客户端应重新读取账号并让用户确认操作。

默认使用本地文件系统。配置 [MinIO](deploy/minio/README.md) 后，浏览器可通过同源签名 URL 直传分片，Worker 从私有暂存桶校验 MP4、长度和 MD5，再由发布事务登记正式媒体。旧文件和新对象共用 `/media/` 路径。备份需覆盖数据库、本地文件和已登记对象。

## 快速启动

### 1. 准备环境

安装 Git、Docker Engine 或 Docker Desktop，以及 Docker Compose v2。使用容器启动时，无需在宿主机安装 Go、Node.js 或数据库。

```bash
git clone https://github.com/ZoeySigel/owlet-video.git
cd owlet-video
cp .env.example .env
```

Windows PowerShell 使用 `Copy-Item .env.example .env` 复制配置文件。

在 `.env` 中配置以下变量。示例值用于本地开发，对外部署时应设置独立密码与随机签名密钥。

| 变量 | 用途 |
| --- | --- |
| `MYSQL_ROOT_PASSWORD` | MySQL 管理员密码 |
| `MYSQL_PASSWORD` | 应用数据库用户密码 |
| `REDIS_PASSWORD` | Redis 访问密码 |
| `RABBITMQ_USER` / `RABBITMQ_PASSWORD` | RabbitMQ 账号与密码 |
| `JWT_SECRET` | Token 签名密钥，至少 32 字符 |

### 2. 启动服务

```bash
docker compose up -d --build
docker compose ps
```

Compose 会启动 MySQL、Redis、RabbitMQ，完成数据库初始化与存储目录准备后运行 API、Worker 和 Web。服务就绪后访问 [http://localhost:3000](http://localhost:3000)。

数据库与消息队列数据保存在 Docker 命名卷中，媒体及上传临时文件位于 `data-core/`。RabbitMQ 管理界面位于 [http://localhost:15672](http://localhost:15672)，使用 `.env` 中的 RabbitMQ 账号登录。

### 3. 注册账号

```bash
docker compose exec api /usr/local/bin/owlet-video invite
```

命令会生成有效期为 14 天的一次性邀请码。在网站登录页选择“创建账号”，填写邀请码完成注册。为其他用户开放注册时，可以再次生成邀请码。

### 4. 配置管理员

为一个已注册账号授予管理员权限，将 `YOUR_USERNAME` 替换为实际用户名：

```bash
docker compose exec api /usr/local/bin/owlet-video grant-admin YOUR_USERNAME
```

刷新页面后，从管理入口或 `/?view=admin` 进入后台。管理接口会重新核对管理员角色和账号状态。视频下架保留媒体和互动记录，管理员可恢复。

### 常用操作

```bash
# 查看 API 和 Worker 日志
docker compose logs -f api worker

# 检查数据库与缓存健康状态
curl http://localhost:3000/healthz

# 修改前端后重新构建 Web
docker compose up -d --build web

# 停止服务并保留持久化数据
docker compose down
```

## 项目结构

```text
owlet-video/
├── backend/
│   ├── internal/
│   │   ├── domain/           # 领域模型与接口
│   │   ├── application/      # Feed、推荐、互动、关系与消息服务
│   │   ├── infra/            # 数据库、缓存、消息队列等实现
│   │   └── interfaces/       # 业务接口层
│   ├── test/                 # 业务测试
│   └── main.go               # API、Worker 与管理命令入口
├── frontend/
│   ├── app/                  # Next.js 入口、元数据与全局样式
│   ├── src/                  # 页面、组件、API 客户端与上传逻辑
│   └── scripts/              # 上传与导航测试
├── deploy/                   # 发布、备份、巡检与服务配置
├── .github/workflows/        # CI 与生产发布工作流
├── .env.example              # 本地配置示例
├── compose.test.yml          # 独立测试依赖
└── docker-compose.yml        # 本地完整服务编排
```

## 开发与测试

在宿主机开发需要 Go 1.24 及以上版本、Node.js 22 和 npm。运行 Go 的竞态检测还需要当前平台支持的 C 工具链。

```bash
# 后端
cd backend
go vet ./...
go test -race -count=1 ./...

# 前端
cd ../frontend
npm ci
npm run typecheck
npm run test:upload
npm run test:navigation
npm run build
```

前端开发服务器通过 `npm run dev` 启动，生产构建输出到 `frontend/out/`。API 使用同源路径，单独启动前端时需配置反向代理；完整功能验证可直接使用 Compose 环境。

集成测试通过 `TEST_MYSQL_DSN`、`TEST_REDIS_ADDR`、`TEST_REDIS_PASSWORD`、`TEST_RABBITMQ_URL` 及 `CORE_TEST_MYSQL_DSN`、`CORE_TEST_REDIS_ADDR`、`CORE_TEST_RABBITMQ_URL` 配置依赖。未配置相应依赖时，部分测试会跳过。请使用专用测试数据库与消息队列；`compose.test.yml` 提供独立端口的测试依赖，CI 会启动 MySQL、Redis 和 RabbitMQ 执行集成测试。

### 隔离集成测试

以下命令从项目根目录执行。测试会创建、清理数据库和队列，并清空专用 Redis 测试库，请勿连接共用或线上实例。上传测试需要临时目录所在磁盘有足够余量。

```bash
docker compose -f compose.test.yml up -d --wait
export TEST_MYSQL_DSN='owlet_test:test-password@tcp(127.0.0.1:23306)/owlet_video_test?parseTime=True&charset=utf8mb4&loc=UTC'
export CORE_TEST_MYSQL_DSN='root:test-root-password@tcp(127.0.0.1:23306)/mysql?parseTime=True&charset=utf8mb4&loc=UTC'
export TEST_REDIS_ADDR=127.0.0.1:26379 CORE_TEST_REDIS_ADDR=127.0.0.1:26379
export TEST_RABBITMQ_URL='amqp://owlet_test:test-password@127.0.0.1:25672/'
export CORE_TEST_RABBITMQ_URL="$TEST_RABBITMQ_URL"
(cd backend && go test -race -count=1 ./...)
(cd deploy && python3 -B -m unittest test_monitor test_deploy)
docker compose -f compose.test.yml down
```

只验证发布幂等时，启动上述测试依赖并设置 `CORE_TEST_MYSQL_DSN` 后，在关闭依赖前执行以下命令。测试用 8 个并发请求检查同一上传只创建一条视频及一条 Outbox 事件，另用两个不同上传争用一个键，检查回滚、冲突和再次发布。

```bash
(cd backend && go test -race -v -count=1 -run '^Test(PublicationKey|PublishIdempotency|PublishKeyRace|UploadPublication)$' .)
```

### 浏览器端到端测试

关注与取关测试使用下方的 Playwright 和 `NODE_PATH`，以及测试环境的 `TEST_MYSQL_DSN` 和 `TEST_REDIS_ADDR`。测试会在本机启动 HTTP 服务，创建临时用户和视频记录，覆盖主页与播放页切换、登录账号变化和写入后响应丢失。无需邀请码。

```bash
(cd frontend && npm run build)
(cd backend && OWLET_FOLLOW_BROWSER=1 go test -race -count=1 -run '^TestFollow' .)
```

在独立的本地完整站点运行快速启动流程后，从项目根目录执行。此脚本仅接受本机地址，会消耗一个邀请码，创建账号并发布仓库内的 MP4 样片。它检查 Range 响应、H.264 实际播放、互动和刷新后的持久化。可设置 `CHROMIUM_PATH` 指向本机支持 H.264 的 Chromium。

```bash
npm install --prefix .tools/browser-tests --no-save playwright
.tools/browser-tests/node_modules/.bin/playwright install chromium
export NODE_PATH="$PWD/.tools/browser-tests/node_modules"
E2E_ORIGIN=http://localhost:3000 \
  INVITE="$(docker compose exec -T api /usr/local/bin/owlet-video invite | awk 'END{print $NF}')" \
  node frontend/scripts/test-e2e.mjs
```

要复现发布已提交但客户端未收到响应的情况，给上述命令加上环境变量 `E2E_DROP_PUBLISH_RESPONSE=1`。Playwright 等真实服务端返回 201 后中断这次响应，检查浏览器只初始化一次上传，并用同一个键和请求体重试，收到 200 和相同的视频 ID。每次运行都需要新的邀请码。

## API 概览

登录后，`GET /api/v1/users/:id/follow` 返回当前账号是否已关注目标用户（`following`）。状态不进入公开缓存。对同一路径使用 `PUT` 关注、`DELETE` 取关，返回事务提交后的状态和目标用户粉丝数（`followers`）。同方向重复请求不会重复增减计数。Redis 回填失败时仍以 MySQL 的提交结果为准。

业务接口使用 `/api/v1` 前缀，以下路径均相对于此前缀：

| 模块 | 代表接口 |
| --- | --- |
| 账号与会话 | `POST /auth/register`、`POST /auth/login`、`POST /auth/refresh`、`POST /auth/logout`、`GET /auth/me` |
| 资料与主页 | `PATCH /me`、`POST /me/avatar`、`GET /users/:id`、`GET /users/:id/videos`、`GET /users/:id/follow` |
| 内容发现 | `GET /videos`、`GET /feed-items`、`POST /feed-queries`、`GET /tags/:tag/videos` |
| 对象直传 | `POST /s3/multipart`、`GET /s3/multipart/:id/:part`、`POST /s3/multipart/:id/complete`、`GET /object-uploads/:id` |
| 上传与发布 | `POST /uploads`、`PUT /uploads/:id/chunks/:index`、`POST /uploads/:id/complete`、`POST /videos` |
| 互动与关系 | `PUT/DELETE /videos/:id/like`、`GET/POST /videos/:id/comments`、`PUT/DELETE /users/:id/follow` |
| 消息与通知 | `GET/POST /messages/:peer`、`GET /messages/:peer/history`、`GET /notifications`、`GET /notifications/stream`、`GET /message-center` |
| 观看与播放 | `POST /video-view-events`、`POST /playback-qos-reports` |
| 管理后台 | `GET /admin/overview`、`GET /admin/users`、`GET /admin/videos` |

**重试评论**

登录后向 `POST /api/v1/videos/:id/comments` 发送 `{"body":"评论内容"}`，可携带最长 128 字节的 `Idempotency-Key`。在同一账号下，同一个键只能用于同一视频和同一正文（忽略首尾空白）。首次提交和成功重试都返回 HTTP 201、同一评论 ID 和当前评论数 `commentsCount`。更换视频或改用其他有效正文会返回 HTTP 409 和 `comment_idempotency_conflict`。已删除的评论不会因重试而恢复。不带键时，每次提交独立创建评论。

播放页仅在当前页面内存中保留未确认提交的键。网络中断后可直接再次点击“发表评论”。提交不同内容、切换账号或确认成功后再次发送均使用新键。刷新或离开页面后请先核对评论列表。

浏览器回归测试会让服务端完成写入后再截断响应。按上文配置 Playwright、`NODE_PATH` 和隔离测试库的 `TEST_MYSQL_DSN`、`TEST_REDIS_ADDR`，保持测试依赖运行，从项目根目录执行以下命令。

```bash
(cd frontend && npm run build)
(cd backend && OWLET_COMMENT_BROWSER=1 go test -race -count=1 -run '^TestCommentRetry' .)
```

完整路由与鉴权规则见 [router.go](backend/router.go)、[session.go](backend/session.go) 和 [admin.go](backend/admin.go)。

**私信历史**

私信页面首次请求 `GET /messages/:peer/history`，返回最近 50 条以内的 `items`，按消息 ID 从小到大排列。若 `nextCursor` 非空，将该十进制字符串原样传入 `?before=...`，即可读取严格早于该 ID 的消息。不要用 JavaScript 数值重算游标。新消息不会挤占旧页，重新打开会话可查看最新消息。原 `GET /messages/:peer` 仍返回最近 50 条以内的数组。

新库初始化时会建立 `idx_messages_thread`。已验证的旧库仍能直接读取，启动时不会自动改表。大表建议先用 `SHOW INDEX FROM messages` 核对，若缺少同等索引，可在评估磁盘空间和建索引开销后单独执行 `CREATE INDEX idx_messages_thread ON messages (sender_id, recipient_id, id)`，方便两个方向分别按 ID 定位。

私信翻页测试使用上面的 Playwright、`NODE_PATH` 和测试库 `CORE_TEST_MYSQL_DSN`。测试临时创建独立数据库和本地 HTTP 服务，检查加载失败重试、阅读位置、翻页时发送消息以及切换联系人时取消请求。无需邀请码或运行中的站点。

```bash
(cd frontend && npm run build)
(cd backend && OWLET_MESSAGE_BROWSER=1 go test -race -count=1 -run '^TestMessageHistory' .)
```

`GET /livez` 检查 API 进程存活，`GET /healthz` 检查数据库与缓存状态。数据库不可用时返回 HTTP 503；Redis 不可用时返回 HTTP 200，并在响应体中标记 `status: degraded`。

### 重试发布

`POST /api/v1/videos` 支持可选请求头 `Idempotency-Key`。每次发布选一个新键，推荐直接用本次 `uploadId`。键按作者隔离、区分大小写，限 1 到 128 个 ASCII 字母、数字或 `._:-`，只能传一次。重试时保持账号、键、上传 ID、标题、简介和封面 ID 不变。

| 响应 | 含义 |
| --- | --- |
| 201 | 首次创建成功 |
| 200 | 找到同一条公开视频，返回当前数据，无需重新上传 |
| 400 `invalid_idempotency_key` | 请求头格式不合法 |
| 409 `idempotency_conflict` | 另一份可发布的上传占用了同一作者的键，或重试内容与当前视频不符 |
| 404 `upload_not_found` | 无权访问、上传不可发布，或已发布但没有可重放的公开视频。本地上传无键重复提交仍返回 404 |

直传发布须在请求体保留 `uploadBackend: "object"`。兼容原直传客户端，未携带发布键时可凭本账号已发布的对象上传 ID 取回对应的公开视频。

浏览器遇到网络中断、超时、成功响应无法解析或网关 502/504 时，自动重试最后的发布请求一次。仍无法确认时，可在同一页面保持草稿不变再次提交。刷新页面、切换账号或修改草稿后，请先到个人主页核对。详见[发布重试与一致性](deploy/architecture.md#发布重试与一致性)。

## 部署与运行

**从旧版升级前先暂停写入，排空旧互动队列。** 详细步骤、兼容范围、备份、巡检与回滚见[架构与升级指南](deploy/architecture.md)。

本地环境使用 Docker Compose 和 Nginx。生产环境使用 Caddy 提供 HTTPS、静态文件托管和 API 反向代理，由 systemd 管理 API 与 Worker。

GitHub Actions 的 **Deploy production** 工作流通过手动触发发布：先运行测试，再构建 Linux 二进制与静态前端，将发布包发送至受限 SSH 入口。部署程序按提交版本保存产物，切换当前版本并检查健康状态，检查失败时回滚。推送 `main` 会触发 CI，生产部署需单独触发。

部署相关文件位于 `deploy/`，包括服务器准备脚本、Caddy 配置、systemd 服务、发布程序、备份脚本和定时巡检。运行时配置与凭据由部署环境管理；备份应同时覆盖数据库与媒体文件，并定期验证恢复结果。

## 使用边界

- 单个 MP4 上限 200 MiB，头像和封面各 10 MiB。`MAX_MEDIA_BYTES` 默认 8 GiB，计入已发布视频（含下架）和 24 小时内未发布上传的预留大小。续传复用原额度，上传过期后须重新申请。另需预留 8 GiB 磁盘空间。暂存和媒体目录必须位于同一支持硬链接的文件系统。
- 播放使用原始 MP4，未提供自动转码或多码率自适应播放，编码格式需受浏览器支持。
- 视频下架会从站内列表与公开详情隐藏内容，但已知媒体直链仍可访问。
- 前端采用静态导出和查询参数路由，视频分享地址为 `/?view=watch&id=<视频 ID>`。

## 相关文档

- [架构与升级指南](deploy/architecture.md)
- [后端源码来源说明](backend/UPSTREAM.md)
