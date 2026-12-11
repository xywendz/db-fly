<div align="center">

<img src="logo.png" width="88" alt="db-fly" />

<h1>db-fly</h1>

<p><b>一套内核，三种形态：桌面 GUI、Web 服务、命令行 —— 一个真正统一的数据库工作台</b></p>

<p>MySQL · PostgreSQL · SQL Server · Oracle · SQLite · MongoDB · Redis · Elasticsearch</p>

<p>
  <a href="https://go.dev"><img src="https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white" alt="Go" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MIT-3DA639.svg" alt="License" /></a>
  <a href="#快速开始"><img src="https://img.shields.io/badge/Platform-Windows%20%7C%20Linux%20%7C%20macOS-4C7DFF" alt="Platform" /></a>
  <a href="https://wails.io"><img src="https://img.shields.io/badge/UI-Wails%20v3%20%2B%20Vue3-DF0000" alt="Wails v3" /></a>
  <a href="https://github.com/xywendz/db-fly/actions/workflows/build.yml"><img src="https://github.com/xywendz/db-fly/actions/workflows/build.yml/badge.svg" alt="Build" /></a>
</p>

<p>
  <a href="#快速开始">快速开始</a> ·
  <a href="#功能一览">功能截图</a> ·
  <a href="#支持的数据库">支持的数据库</a> ·
  <a href="#从源码构建">从源码构建</a> ·
  <a href="#参与贡献">参与贡献</a>
</p>

</div>

![db-fly 查询界面：SQL 编辑与结果集](docs/screenshots/query.png)

---

## 为什么是 db-fly

大多数数据库客户端只解决"能连上、能查"这一层，剩下的问题留给用户：桌面版装不了服务器上、Web 版没有桌面端的手感、CLI 又是另一套配置。db-fly 把这些拆开的东西重新拼成一个整体。

| 你常遇到的麻烦 | db-fly 的做法 |
| --- | --- |
| 桌面客户端、Web 面板、CLI 三套工具、三份配置 | **同一套业务内核**编译出三种形态，连接定义 / 查询历史 / 收藏在 GUI 与 CLI 之间共享 |
| 关系库一个工具、MongoDB 一个工具、Redis 又一个 | **8 种数据库一个入口**，类型下拉与功能菜单由后端能力注册表动态生成 |
| 危险操作点一下就直接执行了 | **安全默认**：DDL 与数据回写先生成方言脚本、预览、显式确认才执行 |
| 装个客户端要拉一堆运行时和驱动 | **纯 Go 编译**，无 CGO、无外部依赖，单文件即可运行；桌面端只依赖系统 WebView2 |
| 团队要用，但共享一个 root 账号 | **Web 模式**自带多用户、按用户隔离数据、操作审计日志，一条 Docker 命令自托管 |
| 大数据量一查就把内存打满 | **流式有界**结果集，默认最多 1000 行并给出截断提示 |

---

## 三种形态，同一套体验

| 形态 | 技术栈 | 适用场景 | 产物 |
| --- | --- | --- | --- |
| **桌面 GUI** | Wails v3 + Vue3，纯 Go 编译 | 日常开发、Windows 本机运维 | `db-fly-gui.exe`（含 NSIS 安装包） |
| **Web 服务** | Vue3 前端内嵌 Go 二进制 | 团队共享、容器化部署、远程访问 | `db-fly-server` 单文件 / Docker 镜像 |
| **命令行 CLI** | 纯 Go，`CGO_ENABLED=0` 静态编译 | Linux 服务器、脚本化、跳板机 | `dbctl` |

三者共用 `internal/domain` + `internal/app` 业务内核与同一份 `~/.db-fly` 配置：在桌面端建的连接，`dbctl` 直接可用；CLI 查过的语句，GUI 历史里能重放。

---

## 功能一览

### 连接管理：8 种数据库，一个入口

新建连接时只需选类型，字段、默认端口、认证方式、可用功能菜单全部由该类型的能力声明自动生成 —— 关系型给你 schema 与 DDL，文档型给你 filter / pipeline，键值型给你键空间浏览，不会出现"这个按钮在这里没意义"的情况。

<img src="docs/screenshots/connections.png" width="640" alt="新建连接：按数据库类型选择" />

- 连接配置 CRUD、连通性测试、**连接分组管理**（新建 / 重命名 / 删除 / 上移下移、拖拽或右键移入分组；**未分组连接直接显示在根层级**，不套"未分组"节点）、颜色标记、只读开关、超时、TLS（含跳过校验）、附加参数
- 密码不写入配置文件，由系统凭证库注入
- 类型下拉与功能菜单由后端能力注册表驱动，新增数据库只需实现模块，不动通用层

### 结构化浏览与表设计

连接 → 库（SQL Server / PostgreSQL 含 schema）→ 表 / 视图 / 集合 / 键，树形浏览；字段、索引、外键、建表 DDL 一目了然。改结构不是"直接执行 ALTER"：设计器生成方言脚本 → 预览 → 确认，落库前你永远看得到将要执行的语句。

![表结构设计器](docs/screenshots/structure.png)

### 数据浏览与安全编辑

分页浏览、列过滤与排序、单元格就地编辑、批量选择；改动先进入"待提交"列表，统一预览变更脚本后再应用。只读连接会直接拒绝所有写操作。

![数据浏览与编辑](docs/screenshots/data-grid.png)

### 多查询语言，统一的呈现

SQL、MongoDB filter / aggregation pipeline、Elasticsearch DSL、Redis 原生命令，共用一套编辑器与结果视图：多结果集页签、JSON 文档树、行数上限与截断提示。查询结果可按「每页行数 + 上一页 / 下一页」继续翻页（SQL / MongoDB / Elasticsearch），每次翻页重新执行并把分页条件下推到数据库；Redis 命令不提供通用分页。上图即是同一条 SQL 的执行结果 —— 语法高亮、结果集网格与耗时统计在一屏内完成。

### 导入导出：能出去，也能原样回来

CSV / TSV / Excel（`.xlsx` / `.xlsm`）/ JSON 数组 / NDJSON / SQL；三种数据来源（单表、自定义 SQL、整个数据库）与两种导出内容（仅数据、结构 + 数据）自由组合。文档型数据库（MongoDB、Elasticsearch）支持**无损 JSON 文档往返**，数字、布尔、嵌套结构不会在往返中退化成字符串。

![导出配置](docs/screenshots/export.png)

### Web 模式：多人协作与审计

一个二进制、一条 Docker 命令即可自托管。注册 / 登录、按用户隔离数据与配置、操作审计日志，适合团队内部共享只读或受限连接。

![Web 模式登录](docs/screenshots/web-login.png)

```bash
docker build -t db-fly-server .
docker run -d --name db-fly -p 8080:8080 \
  -v db-fly-data:/data \
  -e DB_FLY_WEB_TOKEN=change-me \
  db-fly-server
```

打开 `http://localhost:8080/login` 注册首个账号（`DB_FLY_WEB_TOKEN` 即邀请码，公网部署务必设置）；如需关闭公开注册，追加 `-e DB_FLY_ALLOW_SIGNUP=false`。

---

## 支持的数据库

| 类型 | `kind` | 默认端口 | 查询语言 | 驱动 |
| --- | --- | --- | --- | --- |
| MySQL / MariaDB | `mysql` | 3306 | SQL | `go-sql-driver/mysql` |
| PostgreSQL | `postgresql` | 5432 | SQL | `jackc/pgx/v5` |
| SQL Server | `sqlserver` | 1433 | SQL (T-SQL) | `microsoft/go-mssqldb` |
| Oracle | `oracle` | 1521 | SQL | `sijms/go-ora/v2` |
| SQLite | `sqlite` | 文件型 | SQL | `modernc.org/sqlite`（纯 Go，无 CGO） |
| MongoDB | `mongodb` | 27017 | filter / pipeline | `mongo-driver/v2` |
| Redis | `redis` | 6379 | 原生命令 | `go-redis/v9` |
| Elasticsearch | `elasticsearch` | 9200 | JSON DSL | 标准库 REST（零依赖） |

Elasticsearch 做了完整的命名空间映射（索引名 `shop.users` → 逻辑库 `shop` + 索引 `users`）、组合索引模板建库、`_bulk` 增删改、NDJSON 无损往返与索引结构克隆，细节见 [`project.md`](./project.md)。

---

## 快速开始

### 桌面端（Windows）

从 [Releases](https://github.com/xywendz/db-fly/releases/latest) 下载：

- `db-fly-setup-windows-amd64.exe` —— 安装版，默认装到 `C:\Program Files\db-fly`，自动创建开始菜单与桌面快捷方式（需要管理员权限）
- `db-fly-gui-windows-amd64.zip` —— 绿色版，解压双击 `db-fly-gui.exe` 即用

> 运行需要 **WebView2 Runtime**：Windows 11 自带；Windows 10 请安装 "Microsoft Edge WebView2 Runtime"。

新建连接 → 选数据库类型 → 填主机 / 端口 / 账号 → 连接后即可浏览对象、执行查询、编辑数据。点击关闭按钮会隐藏到系统托盘，单击托盘图标切换显示；右键菜单可「显示 / 隐藏窗口」「检查更新」「关于 db-fly」与退出。配置与连接数据保存在 `~/.db-fly`，卸载安装包不会删除。

桌面端是**单实例**的：重复双击不会开出第二个进程。若已有实例在运行（例如已隐藏到托盘），会弹出提示并说明持有进程的 PID，从任务栏或托盘切回原窗口即可；确需重启请先从托盘菜单选择「退出 db-fly」。

### 30 秒试用（无需任何数据库）

```bash
# 用本地 SQLite 文件建一个连接，立刻开始浏览
dbctl conn add --name demo --kind sqlite --host ./demo.db
dbctl repl --conn demo
```

### 命令行 CLI

```bash
# 新增连接（同名即更新；--params 为 key=value 逗号分隔）
dbctl conn add --name dev --kind postgresql --host localhost --port 5432 \
  --user postgres --password secret

# Elasticsearch 额外参数示例
dbctl conn add --name es --kind elasticsearch --host localhost --port 9200 \
  --user elastic --password change-me --tls false \
  --params "auth=basic,namespaceSeparator=."

dbctl conn list
dbctl repl --conn dev        # 进入交互式查询 REPL
dbctl info                   # 查看运行环境与已注册模块
```

常用子命令：`conn`（list / add / test / rm）、`db`（list / create / alter）、`schema`（show / ddl / alter / create-table / drop / apply）、`query`、`data browse`、`edit`、`import`、`history`、`favorite`、`repl`、`info`。任意命令加 `--help` 查看参数。

### 服务端二进制

```bash
db-fly-server -port 9000              # 监听 127.0.0.1:9000
db-fly-server -addr 0.0.0.0:8080      # 监听全部网卡
DB_FLY_WEB_PORT=8080 db-fly-server    # 等价环境变量写法
```

`DB_FLY_DATA_DIR` 可指定账号表与用户数据根目录，`DB_FLY_UPLOAD_DIR` 指定导入文件暂存目录。

服务端同样做**单实例**校验，粒度是数据目录：同一数据目录启动第二个进程会被拒绝并提示持有者 PID。需要并行多开时用 `-data-dir`（或 `DB_FLY_DATA_DIR`）指向不同目录即可。

---

## 安全设计

- **先看后执行**：DDL、截断、删表、数据回写一律先生成方言脚本并预览，显式确认后才提交
- **只读连接**：连接级开关，开启后所有写操作被拒绝
- **密码不落盘**：连接配置文件不含密码，运行时由系统凭证库注入
- **参数化回写**：数据编辑使用参数化语句，不做字符串拼接
- **有界结果集**：流式消费 + 默认 1000 行上限，避免误查大表拖垮进程
- **用户隔离**：Web 模式每个用户独立数据目录与运行时，附操作审计日志
- **单实例运行**：启动时锁住数据目录下的 `instance.lock`，同一数据目录只允许一个进程；锁由内核随进程释放，崩溃或强杀都不会残留死锁

---

## 从源码构建

### 环境要求

| 工具 | 版本 | 说明 |
| --- | --- | --- |
| Go | 1.26.0+ | 编译后端（纯 Go，无需 gcc） |
| Node.js / npm | 20+ | 构建 Vue 前端 |
| wails3 CLI | `go install github.com/wailsapp/wails/v3/cmd/wails3@v3.0.0` | 图标 / PE 资源生成（GUI 需要） |
| Task | 任意 | `wails3 build` 的任务运行时 |
| WebView2 Runtime | Windows | GUI 运行期渲染 |

### 构建命令（仓库根目录）

```bash
task build                 # 桌面 GUI → dist/db-fly-gui.exe
task build:web             # Web 模式 → dist/db-fly-server（前端内嵌）
task build:all             # 两者都构建
task verify                # gofmt / build / vet / test + vue-tsc + vite build

# Linux / macOS / Git Bash 构建 Web 服务端
bash build/web.sh
VERSION=v1.0.0 GOOS_TARGET=linux GOARCH_TARGET=arm64 bash build/web.sh

# 纯命令行（任意平台）
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o dist/dbctl ./cmd/dbctl
```

本地打安装包：先 `./build/gui.ps1`，再 `./build/installer.ps1`（或 `task package`），需要 NSIS 3 的 `makensis` 在 PATH 中。

### 发布

`.github/workflows/build.yml` 在 `push`（main / master）、PR 与标签时自动构建；推送形如 `v1.0.0` 的标签会发布以下产物：

```bash
git tag v1.0.0
git push origin v1.0.0
```

- `db-fly-server-linux-amd64.tar.gz`
- `db-fly-gui-windows-amd64.zip`（供桌面端自动更新器使用）
- `db-fly-setup-windows-amd64.exe`（首次安装用）
- `checksums.txt`

> CI 中版本号由 `git describe --tags --always` 注入；本地构建可用 `VERSION`、`GOOS_TARGET` / `GOARCH_TARGET` / `OUTPUT` 覆盖。

### 前端

```bash
cd frontend
npm install
npm run dev          # GUI 开发热更新
npm run dev:web      # Web 开发热更新
npm run typecheck    # 类型检查
npm run build        # GUI 产物
npm run build:web    # Web 产物
```

GUI 与 Web 通过编译期别名 `@/runtime` 物理隔离：GUI 产物不含 fetch 代码，Web 产物不含 `@wailsio/runtime`。

### 开发与测试

```bash
gofmt -l ./internal ./cmd
go build ./...
go vet ./...
go test ./...
powershell -NoProfile -ExecutionPolicy Bypass -File ./build/verify.ps1   # 等价 task verify
```

集成测试需真实数据库，通常带 `//go:build integration` 标签，运行方式见各模块测试文件头部。

---

## 连接配置

连接定义（持久化结构，密码不落盘）：

| 字段 | 说明 |
| --- | --- |
| `name` | 显示名称（唯一） |
| `kind` | 数据库类型，见上表 |
| `host` / `port` | 主机与端口（SQLite 为文件路径） |
| `user` / `password` | 账号与密码（仅运行时存在） |
| `database` | 默认库（可选） |
| `tls_mode` | `false` / `true` / `skip-verify` |
| `read_only` | 只读连接，拒绝所有写操作 |
| `timeout_sec` | 连接 / 语句超时（默认 15 秒） |
| `group` / `color` | 分组与颜色标记（`group` 引用 `connection_groups` 中的分组名；留空表示不属于任何分组） |
| `params` | 各模块自有选项（JSON 字典） |

```jsonc
{ "name": "mysql-prod", "kind": "mysql", "host": "10.0.0.5", "port": 3306,
  "user": "app", "password": "secret", "tls_mode": "true" }

{ "name": "pg-dev", "kind": "postgresql", "host": "localhost", "port": 5432,
  "user": "postgres", "password": "secret", "database": "shop" }

{ "name": "local", "kind": "sqlite", "host": "/var/data/app.db" }

{ "name": "mongo", "kind": "mongodb", "host": "localhost", "port": 27017,
  "user": "root", "password": "secret", "params": { "authSource": "admin" } }

{ "name": "cache", "kind": "redis", "host": "localhost", "port": 6379 }

{ "name": "es-prod", "kind": "elasticsearch", "host": "localhost", "port": 9200,
  "user": "elastic", "password": "change-me", "tls_mode": "false",
  "params": { "auth": "basic", "namespaceSeparator": "." } }
```

---

## 项目结构

```
db-fly/
├── cmd/
│   ├── db-fly-gui/      # 桌面 GUI 入口（//go:build windows）
│   ├── db-fly-server/   # Web 服务入口（全平台，纯 Go）
│   └── dbctl/           # 命令行 CLI 入口
├── internal/
│   ├── domain/          # 实体、值对象、端口契约（仅依赖标准库）
│   ├── app/             # 用例层：连接、查询、结构、数据、导入导出编排
│   ├── bridge/          # Wails 服务层，把 app 暴露给前端
│   ├── httpapi/         # Web 模式 REST / SSE / 上传
│   ├── auth/            # 多用户账号与隔离（Web 模式）
│   ├── cli/             # 命令行命令树（cobra）
│   ├── provider/        # 各数据库业务模块（mysql/sqlserver/postgresql/oracle/
│   │                    #   sqlite/mongodb/redis/elasticsearch + all 注册中心）
│   ├── platform/        # SQL 构造、导出等跨模块实现
│   └── webui/           # 嵌入的 Web 前端产物（//go:embed）
├── frontend/            # Vue3 + TypeScript（GUI / Web 双模式，@/runtime 隔离）
├── build/               # 构建脚本（gui.ps1 / web.ps1 / verify.ps1 等）
├── docs/screenshots/    # README 截图
├── Taskfile.yml         # 构建任务定义
├── Dockerfile           # Web 模式多阶段镜像
└── project.md           # 完整业务设计与架构说明
```

---

## 路线图

- [ ] 查询结果图表化（折线 / 柱状 / 饼图，直接从结果集生成）
- [ ] 连接配置导入导出与团队共享模板
- [ ] SSH 隧道与跳板机支持
- [ ] 更多数据库模块（ClickHouse、DuckDB、TiDB）
- [ ] 桌面端 macOS / Linux 构建

有想优先看到的功能，欢迎在 [Issues](https://github.com/xywendz/db-fly/issues) 里投票或直接提 PR。

---

## 参与贡献

- 提交 Bug / 需求：[Issues](https://github.com/xywendz/db-fly/issues)
- 贡献代码：Fork → 新建分支 → `task verify` 全绿 → 提 PR（请附上改动动机与影响范围）
- 新增数据库模块：实现 `internal/provider` 下的能力接口并在 `provider/all` 注册，无需改动通用层
- 文档与截图改进同样欢迎

如果 db-fly 帮你省下了装三套客户端的时间，欢迎点一个 Star —— 这是对项目最直接的鼓励。

---

## 许可证

本项目基于 [MIT License](./LICENSE) 开源，Copyright (c) 2026 wendongzheng。

你可以自由地使用、修改、分发和商用，只需保留版权声明与许可声明。
