# NectarPush · 蜂鸟推送

把构建结果、告警或业务事件送到邮件、Telegram、Discord、钉钉、飞书和其他通道。一个自托管服务同时提供 Web 工作台、推送 API 和 Webhook 触发入口。

Self-hosted notifications with a web console, a push API and webhook triggers.

[![CI](https://github.com/leunghope/nectarpush/actions/workflows/ci.yml/badge.svg)](https://github.com/leunghope/nectarpush/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
![Go](https://img.shields.io/badge/Go-1.27-00ADD8.svg)

![NectarPush 工作台](assets/workbench.png)

## 从这里开始

**[NectarPush v0.5.0](https://github.com/leunghope/nectarpush/releases/tag/v0.5.0) 已发布**，支持 Linux amd64 和 arm64。首次试用可拉取 `ghcr.io/leunghope/nectarpush:latest`，生产部署建议固定使用 `ghcr.io/leunghope/nectarpush:0.5.0`。

从 **v0.3.0** 起，正式镜像使用 Go 后端，单个进程提供工作台和 API。从 v0.3.0 起 Go 是唯一受支持的正式后端；Node 后端与回滚编排已按 2026-12-29 决定退役，不再提供部署或回滚选项。已有 SQLite 数据可先[备份数据](docs/DEPLOYMENT.md#备份与恢复)，再按独立副本验证升级。

| 想完成的任务 | 入口 |
| --- | --- |
| 安装 Go 发布版 | [单容器运行](docs/DEPLOYMENT.md#单容器运行发布版) · [默认 Compose](docs/DEPLOYMENT.md#compose-部署) |
| 配置域名、升级或恢复服务 | [反向代理](docs/DEPLOYMENT.md#反向代理与登录回调) · [升级与恢复](docs/DEPLOYMENT.md#升级与数据恢复) |
| 从源码构建 | [本地运行 Go](CONTRIBUTING.md#本地运行-go) · [构建镜像](docs/DEPLOYMENT.md#go-版) |
| 从脚本推送并核对每个目标的结果 | [提交推送](docs/API.md#22-提交一次推送) · [判断结果](docs/API.md#23-判断最终结果) · [示例](docs/api-examples/) |
| 查看字段、类型和返回结构 | [OpenAPI 契约](docs/openapi.yaml) |
| 搭建开发环境、添加通道、提交修改 | [贡献指南](CONTRIBUTING.md) |
| 查看版本变化或私密报告问题 | [更新日志](CHANGELOG.md) · [安全政策](SECURITY.md) |

## 在本机试用

1. 准备 Docker。在新目录执行 `git clone https://github.com/leunghope/nectarpush.git`，进入 `nectarpush`。按[首次准备](docs/DEPLOYMENT.md#首次准备)保存两份密钥。
2. 使用[单容器命令](docs/DEPLOYMENT.md#单容器运行发布版)启动发布镜像。确认 `/api/health` 正常后打开 [本机工作台](http://127.0.0.1:3000)，按[初次登录](docs/DEPLOYMENT.md#初次登录)完成管理员改密。
3. 先检查工作台和通道列表。没有授权接收端时到此为止。准备好测试目标后，在「通道」中选择类型、填写配置并保存。「测试发送」会调用对应服务，确认收到后再从工作台发送第一条消息。
4. 在「消息」中查看每个目标的结果和耗时。外部送达还需在接收端确认。需要自动化时，在个人推送设置中配置令牌，参考 [API 指南](docs/API.md)调用同一通道。

## 按场景选择通道

- **把一条告警发到多个地方**。建立群组，选中已有通道。某个子通道失败时，可以在消息详情中查看失败项并按需重试。
- **接入第三方事件**。在 Webhook 管理页创建触发器，从 JSON 中提取字段并填入模板。出站 Webhook 通道则把生成的消息发送到外部 HTTPS 服务。
- **实时查看消息**。工作台通过 SSE 接收事件。独立客户端可通过 WebSocket 接收推送。异步提交后，用消息 UUID 查询最终状态。

[通道验证记录](docs/DEPLOYMENT.md#通道验证)区分真实接收、模拟测试和占位能力。腾讯云告警仍是占位通道。

## 运行边界

前端和 API 共用端口。默认数据库为 SQLite，另可选 MySQL 和 PostgreSQL；生产数据库迁移需单独授权，现有生产实例本轮未修改。只支持 Go 单后端，不再提供 Node 回滚部署。远端数据库生产连接默认验证服务器证书和主机名，最小权限运行账号与迁移账号分离。异步投递在进程内执行，重启后请先核对未完成的消息与接收端记录，再决定是否重发。数据库选择、TLS 与恢复见[数据库支持](docs/DATABASE.md)，完整构建与验证命令见[贡献指南](CONTRIBUTING.md#构建和验证)。公网访问请配置 HTTPS 和允许来源，并检查[公开正文与凭据](docs/API.md#11-凭据和公开数据)。

## 致谢

NectarPush 参考了 [songquanpeng/message-pusher](https://github.com/songquanpeng/message-pusher)（MIT）的功能设计，从零独立实现，代码与该仓库无关。感谢原作者带来的灵感。

## 许可证

[MIT](LICENSE) © NectarPush Authors
