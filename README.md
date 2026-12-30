# AIdea Server

English | [简体中文](./README.zh-CN.md)

<a href="https://trendshift.io/repositories/855" target="_blank"><img src="https://trendshift.io/api/badge/repositories/855" alt="mylxsw%2Faidea-server | Trendshift" style="width: 250px; height: 55px;" width="250" height="55"/></a>

AIdea Server is evolving into the backend runtime for an open-source Personal AI Agent. V3 is in development on `main` and has no official release yet. Use V2 for daily use or self-hosting.

[Official Website & V2.0 Downloads](https://aidea.gulu.ai) · [Web App (V2.0)](https://app.aicode.cc)

## Versions

| Version | Branch / Tag | Status |
| --- | --- | --- |
| V3 | [`main`](https://github.com/mylxsw/aidea-server/tree/main) | Personal AI Agent runtime, in development and unreleased |
| V2 | [`v2.x`](https://github.com/mylxsw/aidea-server/tree/v2.x) branch / [`2.0.1`](https://github.com/mylxsw/aidea-server/tree/2.0.1) frozen snapshot tag | For daily use or self-hosting. |
| V1 | Date-based release tags through [`202404071800`](https://github.com/mylxsw/aidea-server/releases/tag/202404071800) | Archived historical releases (see [Releases](https://github.com/mylxsw/aidea-server/releases)) |

```bash
git checkout v2.x          # V2 branch
git checkout 2.0.1         # Frozen V2 snapshot
git checkout 202404071800  # Historical V1 tagged release
```

## V3 Development Goals

V3 aims to support Claude, GPT, Gemini, Grok, DeepSeek, Qwen, Kimi, GLM, Doubao, and MiniMax, with access through OpenRouter and custom OpenAI-compatible endpoints.

## Repositories

[Client](https://github.com/mylxsw/aidea) · [Server](https://github.com/mylxsw/aidea-server) · [Homepage](https://github.com/mylxsw/aidea-homepage) · [Docker Deployment (V2)](https://github.com/mylxsw/aidea-docker)

## V2 Self-Hosting & Code Reference

[Deployment guide](https://github.com/mylxsw/aidea-server/blob/v2.x/docs/deploy.md) · [Assisted deployment](https://github.com/mylxsw/aidea-server/blob/v2.x/docs/deploy-vip.md)

The existing Go service follows the V2 architecture in the [`v2.x` source tree](https://github.com/mylxsw/aidea-server/tree/v2.x). It uses [Glacier](https://github.com/mylxsw/glacier) for dependency injection and [Eloquent](https://github.com/mylxsw/eloquent) for database access. The V3 architecture is still evolving.

- `main.go` · Service entry point
- `api/` · OpenAI-compatible and billing APIs
- `server/` · AIdea client API
- `pkg/` · Model adapters and data access
- `internal/` · Payments, task queues, and billing logic
- `config/`, `migrate/` · Configuration and database migrations

```bash
go build -trimpath -o build/debug/aidea-server main.go
```

## Community

Follow [@mylxsw on X](https://x.com/mylxsw) for product updates and development progress.

Add `x-prometheus` on WeChat for an invitation to the technical discussion group, or scan the QR code below to follow the WeChat official account.

<img src="https://github.com/mylxsw/aidea-server/assets/2330911/376a3b9f-eacd-45c6-9630-39eb720ba097" alt="WeChat Official Account QR code" width="500">

## Star History

<a href="https://star-history.com/#mylxsw/aidea-server">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=mylxsw/aidea-server&type=Date&theme=dark" />
    <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=mylxsw/aidea-server&type=Date" />
    <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=mylxsw/aidea-server&type=Date" />
  </picture>
</a>

## License

MIT
