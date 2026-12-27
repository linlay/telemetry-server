# Telemetry 升级整体规划

将现有 `Error Hub` 平滑升级为 **`telemetry`（Telemetry）**——面向研发与产品运营团队的、克制透明的**全端质量观测、用户反馈与灰度发布平台**。

所有部署使用统一名称和协议，项目及环境负责数据隔离。没有品牌选择、品牌字段或按品牌划分的数据库。

**实施进度** · 本仓库与 [telemetry-website](https://github.com/linlay/error-hub-website) 已实现 Phase 0 至 Phase 3 的 Telemetry 接收服务、管理台、签名发布和自动化回归。保留合仓版本的项目异常库结构。旧分仓版本的升级约束见[第一次使用](../README.md#第一次使用)。Desktop 的采集、授权和配置切换，以及 Transit Hub 的退场由相关仓库独立处理。接入时以 [API v1](02-api.md)、[主库容量](../README.md#主库写入与容量) 和[签名配置](../README.md#启用灰度发布)为准。

---

## 一、定位与核心原则

### 1.1 升级背景与目标
1. **以异常监控为第一核心继续增强**：兼容合仓版本的 Error Hub 上报协议、项目数据与排查能力。
2. **接管 `transit-hub` 终端职责**：`transit-hub` 后续将逐步下线终端上报与用户反馈功能，由本平台统一承接设备版本/环境画像与意见反馈，收口客户端上报入口。
3. **原生适配多形态部署**：不仅服务 Desktop 智能体桌面端（内嵌 `webclient`、`platform`）和 `mobile`，还前瞻适配未来**部署在 Linux 服务器上的独立云端版 `webclient` 与 `platform`**。
4. **补齐产品迭代闭环**：在异常监控之外，补齐「版本与本地工具链环境画像」「意见反馈」「按日汇总的使用习惯洞察」「克制透明的灰度测试」四大能力，形成 **发现问题 → 听取反馈 → 看清环境与用法 → 灰度验证修复** 的研发闭环。

### 1.2 隐私与信任红线（Privacy & Trust Charter）
本平台坚持**“只观察、不越界操控；默认透明、隐私最小化”**原则，避免用户产生“被监控/被远程控制”的体验：

- **绝不静默操控**：客户端所有上报与配置拉取均由客户端主动发起，用户可见且可随时关闭。
- **严格字段白名单**：延续现有 `exactObject` 严格校验策略，拒绝未知字段、重复键和 `null`。
- **零内容侵入**：绝不采集对话正文、提示词、本地文件路径、环境变量、`$PATH`、已装软件包列表、访问网址、硬件序列号或原始 IP。
- **自由文本边界**　除用户主动填写的意见反馈、服务端脱敏短错误消息和[桌面画像的设备名称](02-api.md#环境画像)外，客户端字段只允许枚举值、规范化版本号、计数或分桶区间。
- **单机轻量交付**：保留单二进制 Go（内嵌 React 前端）+ 纯 Go SQLite + 离线 Docker 打包的极简运维基因。

### 1.3 明确暂不实施项（后续审慎评估）
- **远程实时指令下发（WebSocket / SSE 推送控制命令）**：容易引发用户“被监控/被操控”反感，本期不做。
- **安装包与扩展/插件二进制制品托管**：体积大且会模糊产品边界，本期仅在灰度通道中管理版本号、更新说明、下载链接与校验和元数据，不直接托管大文件。

---

## 二、核心能力规划（按优先级排序）

### P0：异常监控（Errors）
- **异常监控**沿用 `POST /api/v1/events`，各项目分别使用 `<projectId>.sqlite`，保留问题归组、状态流转、复发检测和 180 天 UTC 趋势。
- **多形态区分**：结合运行形态标签（`desktop_bundled` / `standalone_linux` / `browser` / `mobile`），清晰区分桌面内嵌组件与未来独立 Linux 云端部署的稳定性表现。

### P1：版本信息与本地工具链环境画像（Environment Profile）
针对智能体桌面端高度依赖用户本机 Shell 与开发工具链的特点，提供经过用户授权、按白名单采集的环境画像：

- **上报节奏**：低频克制——客户端启动后延迟检测并上报，同一设备每 24 小时最多上报一次（版本或工具链变更时允许立即刷新一次）。
- **采集维度**：
  - **产品与部署信息**：`X-Project-ID` 请求头、`deploymentMode`（`desktop_bundled` / `standalone_linux` / `browser` / `mobile`）、`channel`（`stable` / `beta` / `canary` / `internal`）、主版本号与内嵌子组件版本（如 `desktop`、`webclient`、`platform`）。
  - **操作系统信息**：`os`（`darwin` / `win32` / `linux` / `ios` / `android`）、`osVersion`（规范化具体版本，如 `15.3.1`、`10.0.26100`、`ubuntu-24.04`）、`arch`（`arm64` / `x64` / `amd64`）。
  - **本地工具链白名单（`toolchains`）**：客户端在后台做极轻量版本探测，**有安装就上报规范化版本号，未安装、未探测、超时或无法规范化均省略**，严格禁止路径、环境变量和已装包清单。按生态分组的白名单清单：
    - **Shell 环境**：`powershell`（Windows 自带 5.x）、`pwsh`（PowerShell 7+）、`zsh`、`bash`、`fish`
    - **Python 生态**：`python`（`python3`/`python`）、`py`（Windows Python Launcher）、`pip`、`uv`、`poetry`、`conda`
    - **Node / JS 生态**：`node`、`npm`、`pnpm`、`yarn`、`bun`、`deno`
    - **Java / JVM 生态**：`java`、`maven`、`gradle`
    - **Go / Rust / 其他运行时**：`go`、`rustc`、`cargo`、`dotnet`
    - **包管理与工程工具**：`homebrew`（macOS/Linux）、`winget`、`choco`、`scoop`（Windows）、`apt`、`dnf`（Linux）、`git`、`docker`、`gh`、`kubectl`
    - 客户端约束：探测须在启动后后台异步执行、单工具超时保护（如 ≤ 1s）、缓存探测结果（仅版本变化或 24h 后刷新），绝不阻塞桌面端启动。
- **管理台视图**：
  - 活跃设备版本分布与升级采纳曲线
  - OS 具体版本与架构分布
  - 工具链检出率与版本分布矩阵（直接指导 Agent 本机工具适配优先级）
  - 桌面内嵌 vs 云端 Linux 独立部署形态占比

### P1：用户意见反馈（Feedback）
正式承接 `transit-hub` 的反馈能力，并与异常监控和环境画像打通：

- **提交内容**：
  - `category`：`bug` / `feature` / `experience` / `performance` / `other`
  - `content`：用户主动填写的正文（UTF-8 纯文本，上限 4 KiB）
  - `contact`：可选，用户自愿填写的联系信息（≤ 128 字符）；已登录 SSO 时以服务端验签账号为准
  - `context`：提交弹窗中**向用户明示并可勾选**的脱敏快照（当前版本、OS 具体版本、架构、运行形态、可选硬件信息、可选关联的近期 `eventIds`）
- **首期边界**：先采用纯文本 + 脱敏快照（避免图片存储膨胀与误截隐私）；表结构预留扩展位以备后续评估。
- **管理台视图**：
  - 反馈收件箱（按分类、状态、版本、OS、项目筛选）
  - 工单状态流转（`open` / `triaged` / `planned` / `resolved` / `closed`）与状态变更历史
  - 详情页展示用户主动附带的环境快照，不含工具列表。用户附带 `eventIds` 时可在当前项目检索异常。四个固定客户端项目提交反馈时须携带安装标识 `X-Device-ID`。

### P2：按日汇总的使用习惯轻量报告（Usage Insights）
用“本地轻量汇总”替代“实时行为埋点”，看清产品真实用法且完全不侵犯隐私：

- **上报机制**：客户端本地按 UTC 日累加计数，UTC 日结束后发送一份固定的最终汇总包（≤ 4 KiB），重试沿用原包。服务端仅接收最近 7 个已结束 UTC 日，按 `project_id + day + device_hash` 去重。
- **白名单统计维度**：
  1. **功能模块活跃度**：直接对齐现有白名单模块（`work-panel`、`browser-use`、`kanban`、`tunnel`、`plugins`、`marketplace`、`conversation-share`、`pet` 等）的当日使用次数。
  2. **智能体工具大类轮廓**：按大类（`shell` / `file` / `browser` / `mcp` / `skill`）统计调用成功数、失败数及耗时分桶（`<1s` / `1-5s` / `5-30s` / `>30s`），不收任何命令名、参数、文件名或对话内容。
  3. **粗粒度会话形态**：当日启动次数、活跃时长分桶（`<5m` / `5-30m` / `30m-2h` / `>2h`），不记录精确在线起止时间戳。
  4. **升级漏斗计数**：`check-update` / `download` / `apply-update` 成功与失败计数。
- **管理台视图**：功能采用率排行、按版本对比的使用变化、桌面端与云端形态的功能使用差异。

### P3：克制透明的灰度测试与发布通道（Gradual Rollout）
通过**只读拉取 + 数字签名**实现无感、可控的灰度发布：

- **功能开关灰度（Feature Flags）**：支持按通道（`stable` / `beta` / `canary` / `internal`）、OS、版本区间、运行形态、内测账号白名单及稳定哈希百分比（`hash(flag + device_id) % 100`）渐进放量。
- **版本通道元数据（Release Channels）**：按通道发布推荐版本号、更新日志、外部下载 URL 与安装包 SHA-256（仅下发元信息，更新决定权完全交由客户端与用户）。
- **安全与回滚机制**：
  - 每次发布或回滚生成不可变快照版本号，通过 **Ed25519 私钥签名**，客户端内置公钥验签防篡改。
  - 支持管理台 **Dry-run 模拟命中测试**、**一键回滚上一快照**，所有发布变更强制写入操作审计日志。
- **质量联动**：灰度开关和通道版本页面直接关联展示该版本的 **Error 异常数/致命率** 与 **Feedback 反馈数**，辅助判断是否继续放量或回退。

---

## 三、系统架构与极简存储设计

### 3.1 总体架构图

```mermaid
flowchart LR
  subgraph Clients["多端客户端与云端实例"]
    Desktop["Desktop 客户端<br/>(主壳 + WebClient + Platform)"]
    Cloud["独立云端部署<br/>(Linux Platform / WebClient)"]
    Mobile["Mobile 客户端"]
  end

  subgraph Hub["Telemetry（单二进制 Go + 嵌入 React UI）"]
    GW["HTTP 网关层<br/>(限流 / 白名单校验 / SSO 验签 / 签名)"]
    ModErr["Errors 模块<br/>(原 Error Hub)"]
    ModProf["Profile 模块<br/>(版本与工具链)"]
    ModFb["Feedback 模块<br/>(意见反馈)"]
    ModUsage["Usage 模块<br/>(匿名使用汇总)"]
    ModRoll["Rollout 模块<br/>(灰度开关与通道)"]
    Platform["公共底座<br/>(Targeting / Ed25519 / Audit / Auth)"]
  end

  subgraph Storage["极简两类 SQLite 存储"]
    MainDB[("catalog.sqlite (WAL)<br/>账号/项目/审计/环境/反馈/使用/灰度")]
    ErrDB[("<projectId>.sqlite<br/>现有各项目异常库（完全不变）")]
  end

  Desktop & Cloud & Mobile --> GW
  GW --> ModErr & ModProf & ModFb & ModUsage & ModRoll
  ModProf & ModFb & ModUsage & ModRoll --> Platform
  ModErr --> ErrDB
  ModProf & ModFb & ModUsage & ModRoll & Platform --> MainDB
```

### 3.2 极简两类库存储方案（已拍板）

采用 **1 个合并后的平台主库 + 保留现有各项目独立异常库**，兼顾简洁性、事务一致性、增量升级与异常写入隔离：

| 数据库文件 | 存放内容 | SQLite 模式与设计考量 |
| --- | --- | --- |
| **`catalog.sqlite`**<br>（平台主库） | • 既有：`accounts`、`sessions`、`projects`<br>• 新增：`audit_log`、`client_profile`、`client_profile_daily`、`feedback`、`feedback_history`、`usage_daily`、`usage_device_dedup`、`rollout_flag`、`rollout_channel`、`rollout_snapshot` | • 启用 `WAL` 模式支持读写并发<br>• 管理操作与审计日志在同一事务原子提交<br>• `rollout_snapshot` 发布后常驻内存缓存，客户端拉取零 DB 读压<br>• 限制单设备写入频率，万台设备每天各上报一次画像平均约 0.116 次请求/秒，峰值另计 |
| **`<projectId>.sqlite`**<br>（各项目异常库） | • 完全保持现有表结构：`desktop_error_issue`、`desktop_error_event`、`report_account`、`issue_history`、`daily` | • 沿用合仓版本的项目库<br>• 隔离异常风暴写锁与 30 天 / 5 万条滚动淘汰，不将异常明细复制到主库 |

> **演进预留**：未来若活跃设备规模增长到十万级以上，只需将 `client_profile*` 与 `usage_*` 拆入独立文件即可，前期绝不过度拆库。

### 3.3 平台主库结构（`catalog.sqlite`）

Phase 0 至 Phase 3 的完整建表语句以 [catalog.sql](../internal/store/schema/catalog.sql) 为准。[初始化代码](../internal/store/catalog.go) 校验旧项目表，开启 WAL 和外键，串行处理写事务，并为看板提供独立只读连接。

| 表 | 写入时机及数据边界 |
| --- | --- |
| `accounts`、`projects`、`sessions` | 首次初始化、项目配置变化、管理操作、登录退出和过期清理。会话读取不续期 |
| `audit_log` | 管理操作与审计同事务。180 天且最多 5 万条，不存凭证、正文和联系方式 |
| `client_profile` | 每项目每安装实例保留一条，24 小时内最多一次常规上报和一次版本变更刷新。90 天未活跃清理，全库上限 10 万条 |
| `client_profile_daily` | 只存项目、UTC 日期、部署形态、应用版本、系统和数量。每项目每天最多 1024 组，保留 180 天，同日升级修正原分组 |
| `feedback`、`feedback_history` | 主动提交和手动变更时写入。快照可空。全库最多 1 万条反馈，每条最多 100 次状态变更，180 天后级联清理 |
| `usage_device_dedup` | 每个项目和 UTC 日独立计算的安装摘要，仅覆盖最近 7 个已结束的 UTC 日。每项目每天最多 10 万份 |
| `usage_daily` | 每项目每天最多 128 组部署形态、版本和系统组合，按指标合并计数，保留 180 天 |
| `rollout_flag`、`rollout_channel` | 管理员修改草稿时写入，每项目最多 100 个开关、4 个通道，合计最多 250 KiB |
| `rollout_snapshot` | 管理员发布或回滚时与审计同事务写入，每项目保留最近 50 版。启动时验签恢复内存快照，拉取不访问数据库 |

设备并发上报仍会形成短时写入高峰。异常上报、页面浏览、会话验证和重复上报不会更新主库的访问时间。反馈正文和联系方式只允许管理员查看。

### 3.4 后端代码模块化演进（`telemetry-server`）

```text
internal/
  platform/          # 严格 JSON、模块白名单与审计
  modules/
    errors/          # 按来源校验打包位置与错误分类
    profile/         # 版本与本地工具链环境画像
    feedback/        # 意见反馈与状态流转
    usage/           # 零隐私日汇总使用洞察
    rollout/         # 灰度匹配、版本通道、Ed25519 签名与内存快照缓存
  gateway/           # HTTP 路由、会话、JWT 验签、限流、项目目录与嵌入前端托管
  store/             # SQLite 打开（WAL 配置）与 schema 管理
```

---

## 四、API 与安全契约

所有客户端接口延续相同安全红线：禁止 `Cookie` / `Referer` / `X-Api-Key` / 自报账号头；`application/json` 严格白名单校验；单项目独立限流；固定客户端按需复用 RS256 登录 Access Token（`typ=at+jwt`），统一要求 telemetry 权限。

### 4.1 客户端接口清单

| 接口 | 用途 | 身份模式 | 返回 |
| --- | --- | --- | --- |
| `POST /api/v1/events` | 异常上报（**100% 保持原样兼容**） | 匿名 / SSO JWT / Service Token | `204` |
| `POST /api/v1/profile` | 上报版本、OS 具体版本与本地工具链版本 | 匿名（`X-Device-ID`）/ Service（`X-Instance-ID`） | `204` |
| `POST /api/v1/feedback` | 用户主动提交意见反馈 | 固定客户端携带 `X-Device-ID`，可选 SSO 访问令牌 | `201 {"feedbackId":"..."}` |
| `POST /api/v1/usage` | 每日匿名使用习惯汇总包 | 匿名（`X-Device-ID`）/ Service（`X-Instance-ID`） | `204` |
| `POST /api/v1/rollout` | 拉取命中的灰度开关与版本通道元数据 | 匿名 / 可选 SSO JWT / Service Token | `200`（签署实际返回的决策） |

### 4.2 新增客户端契约样例（见 `contracts/v1/`）

#### 环境与工具链画像（`POST /api/v1/profile`）
```json
{
  "deploymentMode": "desktop_bundled",
  "channel": "stable",
  "version": "0.6.0",
  "components": {
    "desktop": "0.6.0",
    "webclient": "0.6.0",
    "platform": "0.6.0"
  },
  "os": "darwin",
  "osVersion": "15.3.1",
  "arch": "arm64",
  "toolchains": {
    "zsh": "5.9",
    "homebrew": "4.4.12",
    "node": "22.12.0",
    "npm": "10.9.0",
    "pnpm": "9.15.0",
    "python": "3.12.7",
    "pip": "24.3.1",
    "uv": "0.5.14",
    "go": "1.26.0",
    "java": "21.0.5",
    "maven": "3.9.9",
    "git": "2.47.1"
  }
}
```
> Windows 示例中 `toolchains` 明确区分 `"powershell": "5.1.26100"` 与 `"pwsh": "7.4.6"`，同时支持探测 Windows Python Launcher（`"py": "3.12"`）以及 `winget` / `choco` / `scoop`；未安装或探测失败的工具一律省略。独立 Linux 云端部署上报 `"deploymentMode": "standalone_linux"`，仅附带服务端相关工具链或省略 `toolchains`。

#### 意见反馈（`POST /api/v1/feedback`）
```json
{
  "feedbackId": "00000000000000000000000000000010",
  "category": "bug",
  "content": "Windows 下执行 Maven 构建时编码乱码，切换到 pwsh 7 后正常。",
  "contact": "",
  "context": {
    "deploymentMode": "desktop_bundled",
    "version": "0.6.0",
    "os": "win32",
    "osVersion": "10.0.26100",
    "arch": "x64",
    "hardware": {"cpuCores": 8, "memoryGB": 16},
    "eventIds": ["00000000000000000000000000000001"]
  }
}
```

#### 零隐私使用汇总（`POST /api/v1/usage`）
请把 [usage.json](../contracts/v1/usage.json) 的日期替换为昨天的 UTC 日期。模块计数、工具成败与耗时分布、升级漏斗的[字段约束及统计口径](02-api.md#按日使用汇总)与管理台一致。

#### 灰度与通道拉取（`POST /api/v1/rollout`）
使用 [rollout.json](../contracts/v1/rollout.json) 的最小上下文，建议每次附加新的随机 nonce。可选登录 Access Token用于匹配内测名单。预置验签公钥后，使用 [verify-rollout.mjs](../contracts/v1/verify-rollout.mjs) 验证实际返回的决策。签名覆盖项目、快照号、请求摘要、评估时间、过期时间、开关和可选更新元数据。完整流程见[只读灰度与版本通道](02-api.md#只读灰度与版本通道)。

### 4.3 管理台 API 扩展（`/admin/*`）
沿用现有同源 JSON + HttpOnly Strict Cookie 会话与管理员/单项目只读成员鉴权：
- `GET /admin/overview`：总览核心指标（活跃设备、版本分布、未解决致命异常、待处理反馈、生效灰度数）
- `GET /admin/profiles/summary`、`GET /admin/profiles/toolchains`、`GET /admin/profiles/versions`
- `GET /admin/feedback`、`GET /admin/feedback/{id}`、`PUT /admin/feedback/{id}`、`GET /admin/feedback/{id}/history`
- `GET /admin/usage/summary`、`GET /admin/usage/modules`
- `GET / PUT / DELETE /admin/rollout/flags`、`GET / PUT / DELETE /admin/rollout/channels`
- `GET /admin/rollout/status`、`GET /admin/rollout/key`、`GET /admin/rollout/quality`
- `POST /admin/rollout/publish`、`POST /admin/rollout/rollback`、`POST /admin/rollout/simulate`（Dry-run 规则模拟）
- `GET /admin/audit`（管理员查看操作审计日志）

---

## 五、管理台前端信息架构升级

保留并延续现有设计语言（通透毛玻璃 / 中性平面 / 暖色纸感 / 蓝晒图纸 4 套主题、明暗模式、中英文切换、移动端响应式），将侧边栏升级为清晰的多域结构：

| 分组 | 菜单项 | 说明 |
| --- | --- | --- |
| **概览** | 总览（Overview） | 全端健康、版本分布、待处理反馈与灰度概况 |
| **质量与反馈** | 异常监控（Issues） | 异常列表、详情和 180 天趋势 |
| | 意见反馈（Feedback） | 反馈收件箱、状态流转、环境快照与异常 Issue 穿透跳转 |
| **环境与洞察** | 版本与环境（Environments） | OS 详细版本、本地工具链矩阵、部署形态（桌面内嵌 vs 云端 Linux） |
| | 使用洞察（Usage） | 功能模块活跃度、智能体工具大类轮廓、按版本对比 |
| | 灰度测试（Rollout） | Feature Flags、通道推荐版本、Dry-run 模拟、快照回滚与异常率联动 |
| **系统治理** | 项目管理（Projects） | 项目与接入说明（扩展新版各接口接入样例与签名公钥展示） |
| | 成员管理（Members） | 只读项目成员管理 |
| | 审计日志（Audit Log） | 关键管理变更留痕（仅管理员可见） |

---

## 六、项目命名与平滑兼容策略

升级保留已有部署和调用入口。

1. **展示与产品名**：管理台标题、文档与发布包对外统一为 **Telemetry**（`telemetry`）。
2. **环境变量平滑兼容**：
   - 已支持 `TELEMETRY_SSO_*`、`TELEMETRY_SIGNING_KEY` 和 Compose 的 `TELEMETRY_PORT`。
   - 启动时兼容读取旧环境变量（`ERROR_HUB_SSO_*`、`ERROR_HUB_PORT`），新旧同时配置时以新变量优先，不破坏老 Compose 与 `.env`。
3. **数据目录与接口兼容**：
   - 继续使用现有 `DATA_DIR` 与 `catalog.sqlite` + `<projectId>.sqlite`，升级时仅在 `catalog.sqlite` 内 `CREATE TABLE IF NOT EXISTS` 新增表并开启 WAL。
   - `POST /api/v1/events` 与既有 `/admin/issues/*` 路由和响应格式保持 100% 向后兼容。
4. **目录与兼容入口**：两个独立仓库放在 `telemetry/` 下。保留现有 Go Module、Compose 服务标识、原卷名与登录 Cookie。新二进制、镜像、离线压缩包均使用 `telemetry`，旧命令 `bin/error-hub` 继续可用。

---

## 七、分期实施路线图与验收标准

按“**底座稳固 → 替换 `transit-hub` → 洞察用法 → 灰度闭环**”分 4 个独立可发布的阶段推进：

### Phase 0：平台骨架与公共底座
- **主要工作**：
  - 启用 `catalog.sqlite` WAL 模式并新增 `audit_log` 表。
  - 后端重组为 `internal/platform` + `internal/modules/errors`，零逻辑改动平移原 Error Hub 代码。
  - 前端重构为多域侧边栏骨架，固定项目名称为 **Telemetry**，完整保留既有 4 套主题与中英文。
  - 补齐 `contracts/v1/` 契约样例文件（`profile.json`、`feedback.json`、`usage.json`、`rollout.json`）。
- **验收标准**：`make check`（Go `-race` 单元测试、`go vet`、Playwright 真实浏览器回归）100% 通过；合仓版本旧库在备份副本上完成启动、历史查询、新事件写入、去重、权限和重启验证。不兼容的独立分仓项目表应在启动时明确报错。

### Phase 1：版本/工具链环境画像 + 意见反馈（完成 `transit-hub` 退场准备）
- **主要工作**：
  - 实现 `POST /api/v1/profile` 与分组工具链白名单校验（Shell、Python/py/pip/uv、Node/npm/pnpm、Java/Maven/Gradle、Go/Rust、Homebrew/winget/apt/git/docker 等，按有则报、无则省略）。
  - 实现 `POST /api/v1/feedback`、反馈状态流转、环境快照展示及与 Error Issue 的联动跳转。
  - 上线管理台「总览」「版本与环境」「意见反馈」页面及接入文档样例。
  - 支持 `deploymentMode` 筛选与分组，提前兼容独立 Linux 云端版 `webclient` / `platform`。
- **验收标准**：Desktop 端可将 `device` 与 `feedback` 全部切换至本平台，`transit-hub` 可平稳下线相关模块；新增完整单元、竞态与端到端冒烟测试。

### Phase 2：按日汇总的使用习惯洞察
- **主要工作**：
  - 实现 `POST /api/v1/usage` 白名单汇总校验与按 UTC 日去重聚合逻辑。
  - 上线「使用洞察」看板（模块采用率排行、智能体工具大类成功率与耗时分布、按版本对比趋势）。
- **验收标准**：单设备同日重复上报幂等不重复计数；严格拦截任意非白名单字段或自由文本；查询响应满足单机轻量性能预期。

### Phase 3：灰度测试与发布通道闭环
- **主要工作**：
  - 实现公共 **Targeting 匹配引擎**、**Ed25519 快照签名器**与内存只读缓存。
  - 实现 `POST /api/v1/rollout`（签署实际返回的个性化内容）及管理台「灰度测试」页面（Feature Flags、版本通道元数据、Dry-run 模拟、一键回滚、审计留痕）。
  - 在灰度详情页聚合展示目标版本的 Error 异常数/致命率与 Feedback 反馈数，完成质量护栏闭环。
- **验收标准**：客户端验签测试、并发拉取压测、快照发布/回滚及审计记录均通过自动化回归。

---

## 八、实施前可按需微调的开放确认项

客户端切换前需核对以下三项。

1. **意见反馈截图**：首期按“纯文本 + 脱敏快照”执行；若桌面端反馈强依赖截图，可再开启受控本地附件方案（限 2 张、单张 ≤ 2 MiB、魔数校验与自动清理）。
2. **`transit-hub` 历史数据**：默认旧数据在 `transit-hub` 只读归档、新平台从零接收；如需要迁移历史反馈，可在 Phase 1 附带一个离线 JSON/SQLite 一次性导入命令。
3. **工具链白名单增删**：可在 Phase 1 协议冻结前最后核对一次 `toolchains` 键名清单，确保与 Desktop 探测脚本字段完全一致。
