# MinIO 生产部署

Owlet Video 使用现有 HTTPS 站点作为 S3 公共入口。Caddy 把分片 `PUT` 和已签名的媒体读取请求转发给只监听回环地址的 MinIO。Go API 通过内网 SDK 管理上传，Worker 校验合并后的 MP4 内容。

## 安装与试运行

本次验证使用社区版 MinIO `7aac2a2c5b7c882e68c1ce017d8256be2feea27f` 和 `mc` `v0.0.0-20251106162529-77f82e18b540` 的 Linux 构建。选择可用的构建并核对二进制来源后，使用 `sudo bash deploy/minio/install.sh MINIO_BINARY MC_BINARY https://owl-et.me` 安装服务器和私有桶。默认数据目录是 `/var/lib/owlet-minio`。生产环境可把独立持久盘挂载到该目录。

1. 在现有数据库执行新版本二进制的 `init-object-storage`。从 `/etc/owlet-video/app.env` 和 `/etc/owlet-video/object-storage.env` 加载配置后执行 `check-object-storage`。
2. 发布 API、Worker 和静态前端。备份生产 Caddy 配置、验证新配置，再重新加载 Caddy。部署 `deploy/backup.sh` 中的备份变更。
3. 在 `/etc/owlet-video/object-storage.env` 配置 `OBJECT_STORAGE_DIRECT_UPLOAD=true` 和测试账号的 `OBJECT_STORAGE_PILOT_USER_ID`，然后重启 API 与 Worker。验证浏览器传输、续传、发布、封面和 Range 播放。清空 `OBJECT_STORAGE_PILOT_USER_ID` 后开放所有账号。

## 历史媒体与回滚

`migrate-object-media` 可以先查看媒体目录的文件数和字节数。`migrate-object-media --apply` 逐文件复制并读回比对 SHA-256，保留原文件和 URL。验证完成后设置 `OBJECT_STORAGE_READ_FIRST=true` 并重启 API 与 Worker。再次执行迁移可核验切换期间仍写入本地的历史上传。

遇到上传问题时设置 `OBJECT_STORAGE_DIRECT_UPLOAD=false`。已创建的对象上传会话和已发布的对象仍可读取。遇到迁移后的读取问题时关闭 `OBJECT_STORAGE_READ_FIRST`，以便优先读取保留的本地副本。上线后选择含对象读取功能的应用版本进行回滚。

备份含 MySQL 转储、已登记的正式媒体对象和现有本地媒体。恢复数据库后，从同一快照的 `media` 目录执行 `restore-object-media` 可恢复私有桶中的正式对象。定期在隔离环境还原并抽测播放。保留生产本地媒体直到恢复验证完成。

## 已运行 9f07983 的站点

本次保留 `object_media.media_key`、`object_uploads`、`object_upload_budgets` 及两个私有桶。**无需建库、清表、运行安装脚本或再次导入媒体。** 原有 `init-core` 只初始化空库。仅在原来完全没有对象表、首次启用该功能时，才在备份后运行 `init-object-storage`。

1. 先按[升级指南](../architecture.md)暂停写入并排空旧互动队列，停止全部旧 Worker。核对 `core_migrations` 的 verified 基线、`video` 的作者与幂等键唯一索引、`outboxes.idx_outbox_pending_created` 和 `object_upload_budgets` 的 ID 1。记录各桶用量、上传状态、登记对象和未投递事件数。新旧 API 对容量预留的理解不同，禁止混合写入。
2. 核对 API、Worker 两个服务的 `object-storage.conf` drop-in 仍引用 `/etc/owlet-video/object-storage.env`。备份任务也必须能读此文件。保留原有密钥、公开 HTTPS 源和回环端点。勿将环境文件或签名 URL 输出到日志。使用服务账号和相同配置运行候选二进制的 `check-object-storage`。该命令检查表和桶，无法替代分片写入、复制和读取实测。
3. 使用已有备份流程生成一致的 MySQL、本地媒体和对象快照。检查 `object-media.json` 条数与登记表一致，抽查内容并在独立环境还原。单独保留两份环境文件和 Caddy、systemd 配置的受控备份。暂存分片、未发布对象和待校验会话不在正式对象快照内，恢复后可能需要重新上传。数据库和对象存储无法跨系统原子提交。异常退出时可出现未登记的副本，应核对上传、视频和登记表后再处理。
4. 确认 Caddy 使用仓库中的同源规则并执行 `caddy validate`。只允许 `PUT /owlet-staging/pending/*`（上限 5 MiB）和正式桶指定路径的 GET、HEAD，保留原 Host、查询参数和 Range。确认 `/media/*` 先代理 API，404 才读取旧目录。既有发布工具只替换应用与静态文件，代理、备份脚本和服务覆盖配置须另行核对。
5. 在写入关闭期间成对切换 API、Worker 及前端，保留旧 release。检查健康状态、Worker 消费与积压、旧媒体播放、两片上传、封面、重复发布、Range、头像与新备份。通过后再开放流量。直传开关关闭时保留对象配置，保护已发布对象和已有会话。仅关闭读取优先级会优先尝试本地文件，纯对象视频仍需 MinIO。
6. 回退时先停写、停止新 Worker 并保留待确认发布记录，再一并切回含 MinIO 的旧 API、Worker 与前端，维持同一数据库、桶、代理和环境文件。核对新旧视频与 Outbox 后再开放。旧程序不支持新发布幂等保证，禁止跨版本盲目重发。正常应用回退无需恢复数据库，直接恢复旧快照会丢失快照之后的写入。

## 接口与隔离验证

- 浏览器使用带会话的 `GET /api/v1/capabilities?upload=1` 判断灰度资格。创建上传、签名、列举分片、完成、取消和状态查询均需登录并检查所有权。已存在的本地会话可继续完成，直传开启后新建本地会话会得到 409 `direct_upload_required`。回退开关只阻止新直传。
- 本地与对象共用全局容量锁。对象会话另保留原有预算行和每账号四个活动会话限制。服务器按存储端分片长度与 ETag 验收，Worker 从私有桶校验内容。只有 `ready` 能发布。发布失败时同一上传可重试，成功后保留上传记录供重放，过期后仅清理暂存对象。已签发的链接在过期前仍可能有效。
- 使用专用 MySQL 与 Redis/RabbitMQ 测试依赖，按项目 README 设置测试变量。另启动全新的本地 MinIO，将 `TEST_MINIO_ENDPOINT` 指向其 `http://127.0.0.1:端口`，通过环境注入测试用 `TEST_MINIO_USER`、`TEST_MINIO_PASSWORD`。测试账号需能创建两个测试桶。执行 `(cd backend && go test -race -count=1 -run '^TestObjectStorageLifecycle$' -v .)`，确认没有跳过。
- 在独立的本地完整站点上使用同源 Caddy、实际 Worker 和生产前端构建。按 README 的浏览器步骤设置本机地址与一次性邀请码，额外设置 `E2E_OBJECT_UPLOAD=1 E2E_DROP_PUBLISH_RESPONSE=1`。脚本用两片 MP4、封面和丢失的发布响应验证直传及播放。关闭直传后去掉 `E2E_OBJECT_UPLOAD`，使用新邀请码验证本地上传。
