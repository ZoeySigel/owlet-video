# Owlet Video 架构与升级指南

适用于已通过 `coreReady` 检查的 GCFeed 实例。此次升级沿用现有 MySQL 表、视图、`/api/v1`、会话 Cookie、媒体路径和消息格式，**无需执行 DDL 或迁移数据**。`init-core` 只初始化空库。更早的旧库导入仍需独立目标库，不属于本次升级。

## 请求与数据流

| 角色 | 职责与故障边界 |
| --- | --- |
| Web | Next.js 静态导出。Nginx 或 Caddy 提供页面与 `/media/` 的 Range 播放，反向代理 API 和 SSE。仅公开媒体目录，禁止暴露暂存目录。 |
| API | Gin 处理鉴权、用户、上传、Feed、互动、私信和管理接口。MySQL 联查会话与账号，按请求确认角色、停用和撤销状态。点赞与收藏在同一事务更新 `interaction_action` 和 `video_stat`。API 无需连接 RabbitMQ。 |
| Redis | 缓存 Feed、视频详情及计数，维护热度与关注索引，辅助限流和通知分发。会话、上传状态、点赞和收藏以 MySQL 为准。 |
| Worker | 与 API 共用二进制，使用 `worker` 模式连接 RabbitMQ。读取 MySQL Outbox，执行关注分发、缓存预热和内容向量生成。核心连接断开或消费者意外退出后由 systemd 或 Compose 重启。 |

视频、统计、标签、上传发布标记和 `outboxes` 记录在一个事务中写入。Worker 确认整批消息已路由到 `owlet.events` 后才写 `published_at`。消费时重新读取公开视频，再投递至 `owlet.core.published` 和 `owlet.core.embedding`。下架视频跳过转发，恢复时产生新事件。按**至少一次投递**处理重复消息。旧版可能在转发前就写入 `processed_events`，仅凭该记录无法判断分发是否完成。

- 中转失败通过 `owlet.retry` 延迟 10 秒，最多重试 3 次，耗尽后进入 `owlet.dead`。
- 核心队列处理失败依次等待 1、2、4 秒重试。仍失败或 JSON 无法解码时，将原消息持久化到同名加 `.dead` 的队列，确认成功后才应答原消息。归档失败会关闭连接，由 RabbitMQ 重投未确认消息。

## 上传与存储

- 单个 MP4 上限 **200 MiB**，每片 5 MiB，末片按剩余长度发送。分片和整文件均校验 MD5。上传状态及续传窗口从创建起算 24 小时，`cleanup` 处理创建超过 48 小时的未发布上传。头像与封面支持 JPEG、PNG、WebP，单张上限 10 MiB。
- `MAX_MEDIA_BYTES` 默认 **8 GiB**，新建上传时按 `video` 表累计大小检查，包含下架视频。能读取磁盘余量时另预留 8 GiB。并发上传没有提前占用额度，合并时分片与整文件会同时占用空间。
- `DATA_DIR/tmp` 与 `DATA_DIR/media` 须位于支持硬链接的同一文件系统。以 API 运行账号验证创建链接的权限，并确认 Web 进程可读媒体。多实例须看到同一套文件。分片传输与合并在事务外进行，同一上传的最终落盘、完成、发布和清理由行锁串行处理。
- 发布在提交前创建视频和封面的硬链接，提交成功后才移除暂存源。数据库与文件系统没有共同事务。进程中断后可能留下两个路径，先核对 `uploads.published`、`video.file_path` 和文件身份。目标与源为同一文件时可复用链接，冲突时不要覆盖。下架不撤销已知媒体直链。

### 发布重试与一致性

如果 MySQL 已提交，客户端却没收到响应，重新初始化上传可能分配新 ID，导致同一份内容再次发布。Web 将 `uploadId` 作为最终发布请求的幂等键。待确认的请求体只保存在当前表单内存中。收到 `publish_failed` 时，客户端保留原请求供手动确认，因为服务端可能在等待提交回执时断开连接。取消操作或切换账号会停止重试。

- 处理**同一上传的并发请求**时，API 先按上传 ID 和当前作者锁定 `uploads` 行。首次发布把键、视频、统计、标签、上传标记和 Outbox 放在同一事务。等待者拿到锁后若发现已发布，在访问暂存文件之前，通过作者和键关联 `videos` 公开视图读取结果。此路径不会再次链接文件或发送事件。
- **不同上传争用同一键**时，由 `video` 现有的 `uk_author_idempotency(author_id, idempotency_key)` 唯一索引仲裁并发写入。数据库存储带版本前缀的键摘要，避免默认不区分大小写的排序规则混淆两个键。无键请求写入 NULL。事务回滚时键随视频记录一起释放，未提交的上传保留暂存源。
- 重试只返回**仍公开且内容匹配的视频**。API 比对由上传 ID 决定的视频路径、去除首尾空白的标题、原样简介和封面路径。返回数据以重新查询时为准，互动计数等可能变化。管理员改过标题或简介后，原请求可能得到 409。下架或删除后不返回视频，已有键仍被占用。

此机制依赖持久化的上传行、视频和唯一索引，无需新表或 Redis 锁。应先更新全部 API 再开放前端重试，回滚时先回退前端。旧 API 忽略该请求头，历史无键发布无法追溯重放。新建上传并使用新键仍可发布相同文件。Worker 继续按至少一次投递处理，文件系统与数据库的故障恢复边界不变。

## 升级顺序

1. 保存当前版本、环境配置和可恢复备份。保持 `JWT_SECRET`、数据库、RabbitMQ vhost 和 `DATA_DIR` 一致。暂停写入，等旧 API 在途请求结束，保持旧 Worker 运行。
2. **先排空旧互动消息再开放新写入。** 确认所有旧 API 都已停止生产消息，连续检查 `owlet.core.action_changed` 的待投递和未确认数均为零。旧消息携带目标状态，迟到的点赞可能覆盖新版已提交的取消操作。新 Worker 保留旧消费者，不能依靠它自动识别过时操作。遇到死信先核对账号、视频、动作和数据库现状，禁止批量盲目重放。
3. 在停写窗口核对 MySQL 与媒体、暂存文件的备份。保留 RabbitMQ 数据卷，`backup.sh` 不备份队列。将 Web、API 与 Worker 切至同一版本，完成下列检查后再放行写入。
4. 发布包仅包含 `bin/` 和 `web/`。已有 systemd 实例需单独把 [monitor.py](monitor.py) 更新到 `/usr/local/libexec/owlet-video-monitor.py`，沿用 root 属主和 0755 权限。旧部署可没有三条新增死信队列，发现任一条时巡检要求三条齐备。任何死信非空或 Owlet 消息总量达到 200 均判异常，连续三次异常后写入告警日志。

将 `RABBITMQ_VHOST` 设为实际 vhost，Compose 默认为 `/`，生产初始化脚本使用 `owlet_gcfeed`。以下两条只读查询分别在 RabbitMQ 节点和应用数据库执行。

```sh
rabbitmqctl -q list_queues -p "$RABBITMQ_VHOST" name messages_ready messages_unacknowledged consumers
```

```sql
SELECT COUNT(*) AS pending, MIN(created_at) AS oldest
FROM outboxes WHERE published_at IS NULL;
```

检查 `/livez` 和 `/healthz` 的响应体。Redis 不可用时后者仍返回 HTTP 200，状态为 `degraded`。另查 Worker 消费者、Outbox 最早待发时间和死信。用隔离账号验证登录刷新、取消已有点赞与收藏、续传发布、拖动播放、关注动态和通知。确认消息持续排出，并核对 `video_embedding` 中对应视频的记录。

## 回滚

暂停写入，保留故障现场和新增数据。将 `current` 切回上一个完整发布目录并重启 API 和 Worker，或恢复对应版本的容器镜像。[deploy.py](deploy.py) 在已有旧版本且新版本健康检查失败时会自动尝试切回。**不要用升级前的快照覆盖当前库，不要清空 Redis、删除媒体或重建消息卷。**

若新版本已接收互动写入，旧版 Redis 键 `interaction:action:v1:*` 与 `video:stat:counter:v1:*` 可能已和 MySQL 不一致。保持互动停写，依据 MySQL 核对并重建受影响的旧缓存，验证历史点赞可取消、重复提交不重复计数后再开放。无法可靠重建时优先修复新版。旧 Worker 不消费新增的 `.dead` 队列，保留消息逐条核对。

## 清理范围

- 删除重复的 HTTP 装配和上传入口、未使用的 YAML 配置及连接初始化。
- 删除会话与上传 Redis 副本、互动分片计数及异步写入生产端，停止声明无人消费的观看事件队列。
- 保留历史导入器、兼容视图和旧互动消费者。升级不会清除现存队列或业务数据。
