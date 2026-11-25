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
