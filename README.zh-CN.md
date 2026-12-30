# AIdea Server

[English](./README.md) | 简体中文

<a href="https://trendshift.io/repositories/855" target="_blank"><img src="https://trendshift.io/api/badge/repositories/855" alt="mylxsw%2Faidea-server | Trendshift" style="width: 250px; height: 55px;" width="250" height="55"/></a>

AIdea Server 正在演进为开源个人 AI Agent 的后端运行时。V3 已在 `main` 分支开发，尚未正式发布。日常使用或自托管请选择 V2。

[官网与 V2.0 下载](https://aidea.gulu.ai) · [Web 在线体验（V2.0）](https://app.aicode.cc)

## 版本说明

| 版本 | 分支 / 标签 | 状态 |
| --- | --- | --- |
| V3 | [`main`](https://github.com/mylxsw/aidea-server/tree/main) | 个人 AI Agent 服务端，开发中，尚未发布 |
| V2 | [`v2.x`](https://github.com/mylxsw/aidea-server/tree/v2.x) 分支 / [`2.0.1`](https://github.com/mylxsw/aidea-server/tree/2.0.1) 冻结快照标签 | 适用于日常使用或自托管。 |
| V1 | 日期型发布标签截至 [`202404071800`](https://github.com/mylxsw/aidea-server/releases/tag/202404071800) | 历史归档版本（详见 [Releases](https://github.com/mylxsw/aidea-server/releases)） |

```bash
git checkout v2.x          # V2 分支
git checkout 2.0.1         # V2 冻结快照
git checkout 202404071800  # 历史 V1 发布标签
```

## V3 开发方向

V3 计划支持 Claude、GPT、Gemini、Grok、DeepSeek、Qwen、Kimi、GLM、豆包、MiniMax 等模型系列，并支持通过 OpenRouter 与自定义 OpenAI 兼容接口接入。

## 代码仓库

[客户端](https://github.com/mylxsw/aidea) · [服务端](https://github.com/mylxsw/aidea-server) · [官网](https://github.com/mylxsw/aidea-homepage) · [Docker 部署（V2）](https://github.com/mylxsw/aidea-docker)

## V2 自托管与代码参考

[部署文档](https://github.com/mylxsw/aidea-server/blob/v2.x/docs/deploy.md) · [代部署说明](https://github.com/mylxsw/aidea-server/blob/v2.x/docs/deploy-vip.md)

现有 Go 服务沿用已冻结在 [`v2.x` 代码树](https://github.com/mylxsw/aidea-server/tree/v2.x) 的 V2 架构，通过 [Glacier](https://github.com/mylxsw/glacier) 管理依赖，通过 [Eloquent](https://github.com/mylxsw/eloquent) 访问数据库。V3 架构仍在演进。

- `main.go` · 服务入口
- `api/` · OpenAI 兼容接口与计费接口
- `server/` · AIdea 客户端 API
- `pkg/` · 模型适配与数据访问
- `internal/` · 支付、任务队列与计费逻辑
- `config/`, `migrate/` · 配置与数据库迁移

```bash
go build -trimpath -o build/debug/aidea-server main.go
```

## 社区交流

欢迎在 X 上关注 [@mylxsw](https://x.com/mylxsw)，获取产品动态与开发进展。

也可以添加微信号 `x-prometheus` 加入技术交流群，或扫描下方二维码关注微信公众号。

<img src="https://github.com/mylxsw/aidea-server/assets/2330911/376a3b9f-eacd-45c6-9630-39eb720ba097" alt="微信公众号二维码" width="500">

## Star History

<a href="https://star-history.com/#mylxsw/aidea-server">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=mylxsw/aidea-server&type=Date&theme=dark" />
    <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=mylxsw/aidea-server&type=Date" />
    <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=mylxsw/aidea-server&type=Date" />
  </picture>
</a>

## 许可证

MIT
