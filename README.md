# Telemetry

单机部署的异常监控、版本与工具链统计、用户反馈、按日使用汇总、签名灰度发布和桌面公告服务。管理台、数据表和接口均按项目隔离，不配置品牌。Go 程序内嵌 React 管理台，运行时只需要 SQLite 数据目录。

- 异常沿用 `POST /api/v1/events`，支持问题归组、版本筛选、趋势、样本和处理记录。
- [环境画像](plans/02-api.md#环境画像)按项目汇总版本、系统、部署形态和工具链。上报端仅发送已检测到的版本。
- [意见反馈](plans/02-api.md#意见反馈)允许只提交用户填写的文字。经用户同意可附带环境快照和事件编号。管理员可在详情里更新状态、查看处理历史、跳转至本项目异常。
- [使用洞察](plans/02-api.md#按日使用汇总)接收已结束的 UTC 日汇总。看板按版本和部署形态展示采用率、工具调用、时长和升级漏斗。
- [桌面公告](plans/02-api.md#桌面公告)使用同一签名密钥。代理仅向客户端新增开放两个 4 KiB POST 路径 `/api/v1/notices` 和 `/api/v1/notices/receipt`，管理路径保持受限。上线前核对企业共享出口限流、可信代理、各环境公钥和真实账号权限。
- [灰度测试](#启用灰度发布)支持先模拟再签名发布，可查看版本质量并回滚。提供开关和更新元数据，客户端自行决定是否更新。
- [升级规划](plans/03-telemetry-upgrade.md)的 Telemetry 侧已实现。本仓库提供请求示例和验签示例。

## 第一次使用

将本仓库与 [telemetry-website](https://github.com/linlay/error-hub-website) 克隆到同一个父目录。

```sh
mkdir -p telemetry && cd telemetry
git clone git@github.com:linlay/error-hub-server.git telemetry-server
git clone git@github.com:linlay/error-hub-website.git telemetry-website
```

构建时从相邻的 `../telemetry-website` 读取管理台。以下命令在 `telemetry-server` 根目录执行。

**旧版升级提示**　请先停服、备份整个数据目录并保留旧程序。首次安装使用空的 `DATA_DIR`。从之前的部署升级时请先核对 `catalog.sqlite` 中的 `projects` 表和客户端协议。

- 表中已有 `name`、`environment`、`kind` 和 `token_hash` 的合仓版本可在备份副本上验证升级。启动会增加主库表并开启 WAL，沿用对应的项目异常表。
- 此仓库旧版本 `eb0cdfd` 的项目表只有 `id` 和 `enabled`，异常账号与趋势字段也不同。新程序会拒绝打开此类旧库，没有自动迁移。请保留旧版与原卷，用独立数据目录或新的 Compose 项目验证新版，切勿清空旧卷。
- 默认客户端项目使用[精简请求体](contracts/v1/client.json)，自行填写的 `userId`、`username` 不会被接收。旧客户端需先适配[新协议](plans/02-api.md)，完成联调后再切换流量。

开发环境使用 macOS 或 Linux、Go 1.26、Node.js 22.12 或更高版本、npm 和 make。

```sh
make build
./bin/telemetry
```

1. 打开 [本机管理台](http://127.0.0.1:8188/)，账号为 `admin`。首次启动会在 `data/initial-password.txt` 写入随机密码，权限为 0600。仅在本机查看，改密后请移除该文件。改密会注销该账号的全部会话。
2. 打开“项目管理”。默认有 `desktop`、`webclient`、`platform`、`mobile` 四个客户端项目，开发和生产使用不同的 Telemetry 实例。
3. 在“接入说明”中查看各接口的地址和请求示例。[Desktop 接入](plans/02-api.md#desktop-接入)只需在环境包的 `desktop-init.json` 中填写一个 `telemetry.baseUrl`，用 `telemetry.features` 选择能力。开启 `error` 后 Desktop 统一发送前三个项目的异常。独立后端可另外创建 `service` 项目，将仅显示一次的令牌保存在服务端。
4. 上报后点击“查看异常”，在详情里查看样本、调用位置和状态变化。需要分发查看权限时，可为成员创建限定在单个项目的只读账号。

[管理台预览](plans/preview.png) · [手机预览](plans/preview-mobile.png) · [工具链](plans/preview-toolchains.png) · [反馈详情](plans/preview-feedback.png) · [使用洞察](plans/preview-usage.png) · [灰度模拟](plans/preview-rollout.png) · [架构与迁移记录](plans/01-architecture.md) · [上报和管理 API](plans/02-api.md)

## 主库写入与容量

`catalog.sqlite` 不接收异常事件、心跳、实时点击流或每次查询的访问日志。看板使用独立只读连接。多台设备的上报可能同时到达，单次请求进入独立的项目限流器，主库写事务串行执行。

| 数据 | 何时写入 | 默认限制 |
| --- | --- | --- |
| 账号、项目、会话 | 初始化、登录退出、改密和管理操作 | 会话 12 小时到期，读取不续期 |
| 管理审计 | 手动管理变更，与业务操作同一事务 | 180 天且最多 5 万条，不含凭证、联系方式和反馈正文 |
| 最新画像 | 每项目每安装实例 24 小时一次，产品、组件或工具版本变化可额外刷新一次 | 每项目每实例一条，90 天未活跃清理，全库最多 10 万条 |
| 画像日统计 | 接收画像时按 UTC 日、项目、形态、版本和系统合并 | 180 天，每项目每天最多 1024 组，同日换版本只算最后一组 |
| 意见反馈 | 用户主动提交，按项目和反馈编号去重 | 保留 180 天，全库最多 1 万条，正文上限 4 KiB |
| 处理记录 | 管理员实际变更反馈状态 | 每条反馈最近 100 次，随反馈删除 |
| 使用汇总 | 每项目每安装实例每 UTC 日只计首份，原包重试不写 | 仅接受最近 7 个已结束的 UTC 日，每项目每天最多 10 万份、128 组版本与系统及部署形态组合 |
| 去重与计数 | 项目与日期隔离的安装摘要单独保存，聚合计数没有安装标识 | 摘要按 7 日接收窗口清理，计数保留 180 天 |
| 灰度草稿与快照 | 仅管理员编辑、发布或回滚时写入。模拟不保存输入，客户端拉取只读内存 | 每项目 100 个开关、4 个通道，草稿总计最多 250 KiB，保留最近 50 个签名快照 |

例如 1 万台安装每天各提交一份使用汇总，每天增加 1 万条短期去重记录，7 天约 7 万条。若这些安装都运行同一系统、形态和版本，每天每项指标只占一行。设备集中上报仍会出现写入高峰，建议客户端错峰发送。

新增画像、日分组、使用汇总或反馈超出容量时返回 `429`，不会覆盖旧数据。启动和每小时清理过期记录。删除后的 SQLite 空闲页可供后续写入复用。数据卷应为主库、WAL 和备份预留空间。异常明细仍在各项目独立库中，每项目最多 5 万条、保留 30 天。

## 管理固定项目

编辑与 Compose 文件同目录的 [projects.yml](projects.yml)。四个默认客户端只写 `name`、`kind`，直接使用名称作为上报 ID。自定义项目还需填写 `environment`。名称去掉首尾空白后为 1 至 48 个字符，环境名使用小写字母、数字、下划线或连字符，以字母或数字开头，最长 32 个字符。类型只能是 `client` 或 `service`。不要写密码、令牌或项目 ID。

每次启动都按名称和环境精确匹配，补齐缺失的项目。自定义项目的 ID 在各数据卷中独立生成。已存在的项目保留 ID、令牌、暂停状态和历史数据。移除条目或改用 `projects: []` 不会删除或暂停项目。更改名称或环境会新增项目，若需要停用原项目，请在管理台操作。重复条目、未知字段、类型冲突会使启动失败，本批项目不会部分写入。

升级时一并更新 `projects.yml`。首次加载新配置会将旧版 production 下同名的默认客户端和原 `platform-desktop` 客户端归入对应固定项目，沿用原数据库、权限及暂停状态。原 `platform` 服务继续使用其独立的项目 ID 和令牌，不接收客户端流量。已有的自定义项目需要保留在部署配置中。

配置创建的服务端项目初始为“待领令牌”，领取前拒收上报。管理员领取时才生成随机令牌，数据库仅存摘要。不要把令牌放入客户端、日志、镜像或版本库。

## 管理台外观与操作

- 点击登录框右上角的调色板，或登录后打开账号菜单，可以切换语言、背景主题和明暗模式。默认使用通透毛玻璃并跟随系统，也可选择中性平面、暖色纸感或蓝晒图纸。偏好保存在当前浏览器中。
- 异常列表支持按事件编号、版本、级别和状态查询。客户端项目可以按上报身份筛选。在“更多筛选”中可选模块和操作系统，带有宿主字段的旧协议项目还可筛选宿主，管理员还可搜索账号。详情中的受影响账号列表支持翻页并可按账号继续筛选。点击趋势图右上角可放大查看当前查询结果的每日分布。
- 手机上点击右上角的菜单切换页面，在表格内左右滑动查看其他列。修改密码和退出登录位于账号菜单中。

## 运行参数

| 环境变量 | 默认值 | 用法 |
| --- | --- | --- |
| `ADDR` | `127.0.0.1:8188` | HTTP 监听地址 |
| `DATA_DIR` | `data` | 相对路径从进程工作目录解析，部署时建议使用绝对路径 |
| `PROJECTS_FILE` | 工作目录中的 `projects.yml`（若存在） | 显式指定路径时文件必须可读，设为空字符串则关闭自动补齐。Compose 只读挂载到 `/etc/error-hub/projects.yml` |
| `INITIAL_ADMIN_PASSWORD` | 空 | 仅在没有账号时生效。指定初始密码后跳过密码文件生成，重启不会重置密码。初始密码、新建账号和修改密码均要求至少 8 个字符，最多 72 字节 |
| `COOKIE_SECURE` | `false` | 使用 HTTPS 访问管理台时设为 `true` |
| `TELEMETRY_ALLOWED_HOSTS` | 本机 | 所有 `/api/v1/` 请求的 Host 白名单。逗号分隔，显式端口必须一致。不配置时仅允许 localhost、127.0.0.1 和 [::1] |
| `TRUSTED_PROXIES` | 空 | 逗号分隔的最后一跳代理 CIDR，仅信任会覆盖 `X-Real-IP` 的代理。直接访问时留空 |
| `TELEMETRY_BINDING_ID_ISSUER` | 空 | CuteJ 登录 ID Token 的签发方，与对应环境的 Desktop 构建一致 |
| `TELEMETRY_BINDING_ID_AUDIENCE` | 空 | 该环境唯一的登录应用受众，与 Desktop 构建一致 |
| `TELEMETRY_BINDING_ID_PUBLIC_KEY` | 空 | 只读挂载的 RSA 公钥 PEM 文件路径，至少 2048 位 |
| `TELEMETRY_BINDING_EMPLOYEE_CLAIM` | 空 | 在验签后的顶层字符串字段中取员工编号，本部署填 `staffno` |
| `TELEMETRY_SSO_ISSUER` | 空 | 受信任的签发者，须与令牌中的 `iss` 完全一致 |
| `TELEMETRY_SSO_AUDIENCE` | 空 | SSO Access Token 中允许此部署使用的受众 |
| `TELEMETRY_SSO_PUBLIC_KEY` | 空 | RSA 公钥 PEM 文件路径，至少 2048 位。容器需只读挂载公钥 |
| `TELEMETRY_SIGNING_ARCHIVE_JWKS` | 空 | 历史快照验签公钥集合的本地路径，换钥时只读挂载，首次部署可省略 |
| `TELEMETRY_SIGNING_KEY` | 空 | 用于 Ed25519 签名的 PKCS#8 PEM 私钥文件路径。留空可编辑和模拟，禁止签名发布、回滚和客户端拉取 |

CuteJ 绑定独立于访问令牌配置。四项缺一或公钥无效即停用。先备好新版客户端，在各环境验证登录及续期的令牌格式、代理透传和日志脱敏，再备份数据库、切换服务并推动升级。旧客户端无法新增或切换归属。停用时清除绑定配置并重建容器，保留数据卷和历史。详见[设备绑定](plans/02-api.md#desktop-接入)。

服务入口为 `bin/telemetry`。部署时只读取 `TELEMETRY_*` 上报配置。Compose 端口使用 `TELEMETRY_PORT`，直接启动用 `ADDR`。

三个 SSO 变量须一起配置。全部留空时，匿名和服务接收正常，客户端携带凭证会得到 401。Desktop 和 Mobile 的投递目标、身份校验与灰度公钥要求见[客户端接入](plans/02-api.md#desktop-接入)。

生产接入应使用 HTTPS，限制管理端访问范围。参见 [Nginx 示例](deploy/nginx.conf.example)。不要把密码、令牌、数据库、用户日志放进版本库。备份时先停服务，再完整复制数据目录并限制访问。

## 启用灰度发布

1. 为此部署准备专用的 Ed25519 私钥，格式为未加密的 PKCS#8 PEM。只允许服务用户读取，单独保管备份。私钥文件存放在仓库和数据卷之外。原生运行时设置 `TELEMETRY_SIGNING_KEY` 为文件路径并重启。不要在该变量中填写私钥内容。
2. 容器运行时可使用以下 Compose 覆盖文件，宿主机源文件须存在且 UID 10001 可读。原有两个 Compose 文件均可叠加该配置。

```yaml
services:
  error-hub:
    environment:
      TELEMETRY_SIGNING_KEY: /run/secrets/telemetry-signing.pem
    volumes:
      - /etc/telemetry/signing.pem:/run/secrets/telemetry-signing.pem:ro
```

3. 管理员调用 `GET /admin/rollout/key`，核对并发布返回的 `jwk`。未配私钥时该值为 null，`publicKey` 仍供管理台和独立审计使用。新建开关默认 0%，例如选择 beta 和 macOS，设置 20%，填入最低版本 0.6.0 后保存。模拟时输入测试安装标识，放量比例从 20% 增至 50% 后原先命中的安装仍然命中。
4. 可在版本通道填写高于当前版本的推荐版本、说明、HTTPS 地址和安装包 SHA-256。模拟只用已保存的草稿。发布会替换该项目全部线上配置，成功后才切换内存快照。回滚将上一版重新签发为下一版本，草稿保持不变。再次发布前请核对差异。
5. 每个数据目录只运行一个实例。配置私钥时，启动先验证每个项目最新快照。签名不匹配会停止启动，请恢复匹配的密钥和数据备份。未配置私钥时其余模块可独立运行。

### 首次发布公钥

部署新版服务端并登录管理台后，在同源浏览器控制台执行以下只读请求，项目名按实际配置替换。复制输出的 JSON 保存为 `rollout.json`，只发布这个文件，不上传私钥、Cookie 或整个接口响应。

```js
const response = await fetch("/admin/rollout/key", { headers: { "X-Project-ID": "desktop" } })
const { jwk } = await response.json()
if (!response.ok || !jwk) throw Error("请检查管理员权限、服务版本及签名私钥配置")
console.log(JSON.stringify({ keys: [jwk] }, null, 2))
```

例如将文件放在静态站点根目录下的 `zenmind/prod/rollout.json`，访问地址就是该站点的 HTTPS 域名加 `/zenmind/prod/rollout.json`。用 `curl -i "$URL"` 核对直接返回 200、JSON 正文和原始 kid。将该完整地址填入桌面 `telemetry.rolloutJwksUrl` 与手机 `report.rollout.jwksUrl`。每套独立签名的环境分别发布。

### 换钥与回退

- 保持 A 签名。把公开对象放入 `{"keys":[…]}`，从官网或 CDN 独立授权的 HTTPS 地址匿名直出，禁止重定向，文件不超过 32 KiB。禁止 Telemetry 写入。两端按品牌、环境固定同一地址，随新版环境包同步发布。
- 每项只含 `kty=OKP`、`crv=Ed25519`、`x`（32 字节公钥的无填充 Base64URL）和 `kid`（原始公钥的 SHA-256 小写十六进制）。从准备环境取得 B，确认线上已能读到 A+B。预留客户端缓存刷新时间，确认旧版退回默认行为可接受，并安排审计工具换钥。
- 存档也放 A+B，用 Compose 覆盖文件只读挂载并设置容器内路径。切 B 后重启并发布快照。启动和规则回滚先验当前公钥，再验存档。规则回滚仍用当前私钥签发。切回 A 时保留双钥存档并重启。
- 回退窗口结束后从线上移除 A，客户端成功刷新时撤销旧决策。存档保留历史快照需要的公钥。泄露时立即撤销，不等双钥窗口，离线设备不会即时收到变更。

## 容器运行

```sh
docker compose up --build -d
docker compose exec error-hub cat /data/initial-password.txt
```

第二条命令只在私有终端中用于首次登录。根目录 Compose 沿用服务名 `error-hub` 和卷名 `error-hub-data`，默认项目名前缀取自目录名。构建需要支持 additional_contexts 的 Docker Compose，并读取相邻的管理台仓库。如之前指定了 `COMPOSE_PROJECT_NAME` 或 `-p`，请继续使用原值。容器数据，与直接运行时的本地数据目录相互独立。端口默认只发布到本机，可用 `TELEMETRY_PORT` 更改。

## 离线发布

1. 本机执行 `make check` 和 `make release`。后者交叉编译 Linux amd64 程序并用本机 Docker 打包。`bin/release-<版本>/` 包含镜像压缩包、已填入镜像版本的 `compose.yml`、`projects.yml` 和 `SHA256SUMS`。镜像不包含项目配置或本地数据。
2. 将这四个文件上传到服务器的独立暂存目录。执行 `sha256sum -c SHA256SUMS`，确认无误后执行 `docker load -i telemetry-<版本>.tar.gz`。离线 Compose 固定使用命名卷 `error-hub-data` 和默认本机端口 `11966`。升级前核实正在使用的卷名并保留原 `.env`，切勿对有数据的卷执行 `down -v`。
3. 升级前先停容器，将原配置和完整数据卷备份到权限受限的目录，保留旧镜像。把新版 Compose 放入部署目录。首次安装一并放入 `projects.yml`，后续升级先比对并合并服务器上的自定义内容。配置文件应允许容器用户 UID 10001 读取。
4. 在部署目录执行 `docker compose up -d --no-build --wait`，检查 `/healthz` 和项目列表。以后修改项目文件后执行 `docker compose up -d --no-build --force-recreate --wait`，确保编辑器替换文件后挂载也更新。回退时使用原配置和旧镜像，若需要还原数据，请停机并另存当前卷后再恢复备份。

## 开发与验证

- `make run` 构建 React 管理台并嵌入 Go 二进制后启动。运行时不需要 Node.js。
- `make test` 运行 Go 竞态测试和静态检查。`make check` 还会构建并运行真实浏览器回归。测试使用临时目录和独立端口。
- macOS 优先使用已安装的 Chrome。也可以设置 `PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH`，或在已安装依赖的 `telemetry-website` 中执行 `npx playwright install chromium`。
- 分开调试时，在 `telemetry-server` 中执行 `go run ./cmd/error-hub` 启动 API。在另一个终端进入 `telemetry-website`，运行 `npm ci` 和 `npm run dev`。Vite 将请求转发至本机 8188。请使用独立的开发数据目录。

本轮 `make test` 通过，覆盖双向换钥重启、历史回滚、禁用签名和非法存档。隔离联调中，桌面与手机均通过 A → B → A 三次签发和原审计脚本复核。网络使用模拟响应。两份 Compose 已核对变量，容器启动、静态发布与真机待验。
