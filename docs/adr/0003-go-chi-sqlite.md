# ADR-0003：后端用 Go + Chi + SQLite（modernc 纯 Go 驱动）

- 状态：已接受
- 日期：2026-12-08
- 决策者：项目所有者

## 背景

后端要提供一个本地 HTTP API + 一次长驻进程 + 一个 MCP stdio server。数据量小、并发低、单用户。

候选：

| 方案 | 优点 | 缺点 |
|---|---|---|
| Go + Chi + SQLite | 单文件部署、跨平台编译、stdlib 够用 | 无 ORM 生态，SQL 手写 |
| Node + Fastify + SQLite | 与前端同语言 | 需 node 运行时；子进程管理与 Windows 信号处理较弱 |
| Go + Gin + Postgres | 生态成熟 | 需装 PostgreSQL，违背「零外部依赖」 |
| Go + 标准库 net/http | 零依赖 | 路由与中间件要自己写，无谓工作量 |

## 决策

**Go 1.27 + `go-chi/chi/v5` + SQLite（`modernc.org/sqlite`）+ `pressly/goose` 迁移。**

具体约束：

- SQLite 驱动必须用 `modernc.org/sqlite`（纯 Go）。**不用** `mattn/go-sqlite3`：它需要 CGO + gcc，Windows 上构建体验差，CI/新机器上容易卡住。
- 路由用 Chi 而非 Gin：Chi 是 `net/http` 的薄封装，handler 签名就是标准 `http.HandlerFunc`，不引入自定义 Context，任何 Go 中间件都能直接用。Gin 的自定义 Context 会绑死生态。
- 迁移用 Goose：SQL 优先、可嵌入二进制（`embed.FS`）、支持 Down。不用 GORM AutoMigrate——它会悄悄改表结构，与「迁移必须可审」的要求冲突。

## 后果

好的方面：

- `go build` 产出单个 exe，拷到别的 Windows 机器就能跑（含数据库驱动）。
- 交叉编译到其他平台只是 `GOOS`/`GOARCH` 的事。
- SQL 手写，查询计划可控，索引能对上（见 `docs/database-design.md` 第 6 节）。
- MCP Go SDK 是官方库（`modelcontextprotocol/go-sdk`），与进程模型天然契合（stdio）。

代价：

- 没有 ORM 的便利，CRUD 手写 SQL。代价可接受：表只有 8 张，查询模式固定。
- `modernc.org/sqlite` 的依赖树较大（编译产物比 mattn 版大几 MB），启动稍慢。可接受。
- 纯 Go 驱动不支持 SQLCipher，数据库不能透明加密（见安全设计 7 节）。

## 被否决的方案

- `mattn/go-sqlite3`：CGO 依赖，Windows 上需要 TDM-GCC/MinGW。踩过一次就够。
- GORM + AutoMigrate：表结构变更不透明，无法 code review，无法安全回滚。
- Postgres/MySQL：为单用户本地工具引入服务端进程，纯属负担。真需要时再迁（SQL 层已隔离在 repository 里）。
