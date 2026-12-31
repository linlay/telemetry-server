# Telemetry API v1

所有 `/api/v1/` 请求使用原始 Host 匹配接收白名单。外部接入请配置 `TELEMETRY_ALLOWED_HOSTS` 并透传原 Host，未授权的域名返回 `403`。

## 异常上报

异常入口 `POST /api/v1/events`。发送单个未压缩的 `application/json` 对象，最多 32 KiB，不带查询参数。协议版本只由 URL 定义。开发和生产分别部署 Telemetry，版本取异常发生时的组件版本。

| 请求头 | client | service |
| --- | --- | --- |
| `X-Project-ID` | 必填 | 必填 |
| `X-Device-ID` | 必填，上报安装标识 | 禁止 |
| `X-Instance-ID` | 禁止 | 必填，服务实例随机标识 |
| `Authorization` | 匿名时省略，认证时发送 Bearer Access Token | 必须使用对应项目的服务令牌 |

默认客户端项目的 `X-Project-ID` 固定为 `desktop`、`webclient`、`platform` 或 `mobile`。自定义项目沿用管理台分配的 ID。设备标识、实例标识和 `eventId` 均为 32 位小写十六进制。禁止重复身份头、Cookie、Referer、API Key 和客户端自报账号。代理需保留上报头，覆盖 `X-Real-IP` 并关闭敏感日志。每项目每分钟每来源 60 次、总计 600 次，含错误请求。浏览器跨站上报需由受信宿主或同源代理转发，避免携带页面 Cookie 与 Referer。

请参考自动测试覆盖的[客户端样例](../contracts/v1/client.json)与[后端样例](../contracts/v1/service.json)。发送时替换编号和时间。对象使用精确白名单，拒绝重复键、额外字段和 null。

- `occurredAt` 是 Unix 毫秒。已满 30 天或超过未来 5 分钟的事件被拒绝，允许的未来时间按接收时间记录。
- 固定客户端发送 `eventId`、`occurredAt`、`version`、`buildId`、`process`、`deploymentMode`、`os`、`arch` 和 `error`。版本为三段数字，构建号为小写 UUID v4，Desktop 缺少构建号时仅允许 unknown 且帧列表为空。桌面三来源限定 darwin / win32，移动端限定 ios / android。
- `error` 只含 severity、module、action、code、type、frames。[来源规则](../internal/modules/errors/desktoperrors/source.go)与[报文校验](../internal/modules/errors/desktoperrors/report.go)共同限定错误组合和最多 20 帧位置。Desktop 和 WebClient 发送打包脚本相对位置，Platform 发送 Go 相对文件与行号，Mobile 保留 Hermes 字节码偏移。禁止原始错误文本、源码、绝对路径和用户信息。
- 独立服务和原有自定义项目沿用 `app`、`runtime`、`breadcrumbs` 结构。后端 `runtime.host` 为 server，`process` 为 service，`breadcrumbs` 为空，可附加已脱敏、最多 512 字节的 `error.message`。
- 固定客户端仅以请求头传递身份。凭据无效拒绝请求。自定义客户端可用 `requireAuth: true` 声明必须认证。

成功或重复命中已保留的事件 ID 返回 204。首次入库的身份和发生时间不可通过重试覆盖。400 表示协议错误，401 表示凭证无效，403 表示项目或权限不匹配，404 表示项目不可用，413 表示过大，415 表示格式错误。超时、408、429、5xx 使用同一个事件 ID 有限退避，遵循 Retry-After。客户端绝不能因错误改用匿名模式。

固定客户端的形态为 `desktop_bundled` 或 `mobile`。服务项目显式声明形态时只允许 `standalone_linux`。

## Desktop 接入

在 Desktop 品牌环境包的 `desktop-init.json` 中配置 `telemetry`。每个环境只填一个 HTTPS 基址，路径固定为 `/api/v1/`，保留末尾斜杠。将示例域名换成该环境的 Telemetry 域名。开发与生产使用各自的部署。

```json
{
  "telemetry": {
    "baseUrl": "https://telemetry.example.test/api/v1/",
    "features": ["device", "error", "usage", "feedback", "rollout"]
  }
}
```

`features` 列出环境允许的能力。只收异常和反馈时填写 `["error", "feedback"]`。未列出的能力关闭。省略整个 `telemetry` 或设置 `"features": []` 可全部关闭。Desktop 按下表将相对路径追加到基址，服务端沿用现有 API。

| 能力 | POST 相对路径 | 发送条件 |
| --- | --- | --- |
| `device` | `profile`、`org/binding` | 自动发送画像，登录验证完成后补充绑定 |
| `error` | `events` | Desktop 主进程自动投递 desktop、webclient、platform 三个项目的异常 |
| `usage` | `usage` | Desktop 按环境配置自动汇总使用情况，仅提交已结束的 UTC 日 |
| `feedback` | `feedback` | 用户主动提交，附带环境快照需另行确认 |
| `notices` | `notices`、`notices/receipt` | 独立开关，与灰度共用构建时核准的公钥地址 |
| `rollout` | `rollout` | 环境包已指定公钥地址时，检查更新可请求灰度决策 |

**账号关联**　`POST /api/v1/profile` 只发送设备画像。登录、恢复或切换账号后，用同一上报设备标识发送一次绑定请求，不带查询参数。退出登录不发送解绑请求。请求体必须为空，禁止分块、重复认证头或混用身份。

```http
POST /api/v1/org/binding HTTP/1.1
Host: telemetry.example.test
X-Project-ID: desktop
X-Device-ID: 00000000000000000000000000000002
Authorization: Bearer <SSO access token>
Content-Length: 0
```

使用 Bearer 访问令牌绑定成功返回 200。`bound=true` 表示设备已关联登录账号，`matched=true` 表示已在组织名册中找到该账号。未匹配时可稍后导入名册。重复绑定同一账号保持幂等，换号时结束之前的绑定。

**CuteJ 设备归属**　仅固定项目 `desktop` 的绑定 POST 可将上例认证头换成 `Authorization: DesktopIdentity <id_token>`。按已核验的登录格式检查 RS256、公钥、签发方、唯一应用受众、主体、签发和过期时间，以及存在的 `nbf`、`azp`。当前格式没有 `typ`、`scope` 或 `project_id`。上线前核对登录和续期样本，若与其他票据无法区分，保持关闭。代理须原样透传认证头且不记录其值。

- 从签名覆盖的指定字段取员工编号，按字符串精确匹配在职名册，保留前导零。成功或有效绑定重复提交返回 204。旧正文等非法请求返回 400，验签失败返回 401 并附 `WWW-Authenticate: DesktopIdentity`。员工不符、停用或已有 SSO 绑定返回 403，有效员工缺画像返回 409。
- 员工详情 `bindings[].source` 保留历史 `staffno`。首次验签或换号时结束旧区间，写入 `id_token`。失败保留上次成功归属，不能据此确认实际操作者。这两种来源不授予 `org/usage` 权限。未过期令牌可在多台已上报画像的设备上使用。
- 名册预览和提交禁止将有上述历史的登录标识换给其他工号，原归属无法确认时也拒绝复用。原样重导和仅调岗保留身份时间，调岗仍写部门历史。更名后旧异常不显示员工，下次验签成功才开启新区间并恢复新异常的员工关联。

**核对网关**　一个域名即可提供全部五项能力。使用组织绑定时，除五个主接口外，反向代理还需转发同域的 `POST /api/v1/org/binding`，保留原始 Host 和 Authorization。健康检查 `GET /healthz` 仅验证服务和数据库连通性。若画像可达而绑定返回 HTML 403，先核对网关的路径和方法限制。若返回 JSON 错误 `Host not allowed`，核对 `TELEMETRY_ALLOWED_HOSTS`。

**Desktop 配置与数据隔离**　画像和使用统计按环境分别启用。停用时清除对应待发数据，更换基址时丢弃旧目标的队列和灰度决策。排查启动后看不到设备的问题时，检查启动日志中的实际基址和 `device` 状态。当天的启动次数要到 UTC 日结束后才会随 `usage` 提交。

Desktop 三个异常来源共用上报专用的安装标识，Mobile 独立生成并持久化随机安装标识。Desktop 异常队列最多保留 50 条、24 小时。入队时匿名的事件始终匿名。CuteJ 三个来源始终匿名，不读取登录凭据。其他品牌任务归属明确且发送时账号一致才读取当前登录凭据，退出或换号后原事件按安装标识匿名发送。

构建时指定 `TELEMETRY_SSO_AUDIENCE`，投递时按接口检查受众与权限，仅向各自已核验的目标发送，不跟随重定向。Hub 配置 `TELEMETRY_SSO_ISSUER`、`TELEMETRY_SSO_AUDIENCE` 和 `TELEMETRY_SSO_PUBLIC_KEY`，验证 RS256 签名、`typ=at+jwt`、iss、aud、sub、iat、exp 和 scope。固定客户端复用普通登录 Access Token，不接受带 project_id 的专票。异常、反馈、灰度和设备绑定使用访问令牌时统一要求 telemetry。画像和汇总不附账号凭据。管理员可以查询账号 ID 和事件发生时上报凭据中的姓名。自定义项目保持原有项目鉴权。

桌面 `telemetry.rolloutJwksUrl` 和手机 `report.rollout.jwksUrl` 指向同一部署的[公钥集合](../README.md#换钥与回退)。仅在 200 后按外层 kid 选钥，验签后核对正文 kid。请求带随机 nonce，签名、请求摘要、项目、快照版本或时效检查失败时仅使用同目标、账号、安装和版本的有效缓存，否则使用默认行为。Desktop 的 updates 和发布条件仅限制已验证的更新，Mobile 的 feedback 控制反馈入口，默认均启用。

## 环境画像

`POST /api/v1/profile`，示例见 [profile.json](../contracts/v1/profile.json)。单个未压缩 JSON 对象，最大 4 KiB。环境与反馈均要求 `Content-Type: application/json` 和单个 `X-Project-ID`，禁止 Cookie、Referer、自报账号头、未知字段、重复键、null 和查询参数。项目暂停后停止接收。每分钟画像最多 600 次/项目、60 次/来源，反馈单独限流至 60 次/项目、10 次/来源。

- 客户端用上报专用的 `X-Device-ID`，不要携带凭证。受控服务使用项目令牌和 `X-Instance-ID`，仅限 `standalone_linux`。两种标识均为 32 位小写十六进制，主库只存按项目计算的摘要。
- `deploymentMode` 允许 `desktop_bundled`、`standalone_linux`、`browser`、`mobile`，`channel` 允许 `stable`、`beta`、`canary`、`internal`。版本为三段数字，可附加如 `-beta.1` 的预发布后缀。可选 `components` 只接受四个内置项目名。
- 仅 `desktop_bundled` 画像可带 `deviceName`。Desktop 优先使用本机配置名称，否则取主机名，不拼接系统用户名。最多 96 个字符，去掉首尾空白，排除控制字符、换行和路径分隔符。名称可能识别个人，仅管理员可在设备和异常详情中查看，不作为设备标识。先升级接收端，再发布带名称的 Desktop，旧接收端会拒绝未知字段。
- `os` 允许 darwin、win32、linux、ios、android。`osVersion` 为一至四段数字，Linux 也允许如 `ubuntu-24.04` 的规范标识。`arch` 允许 arm64、x64、amd64。
- 画像和反馈快照共用可选 `hardware`，仅含品牌、型号、CPU 型号与逻辑核数、GPU 型号、整数 GB 内存和剩余磁盘区间。型号只出现一次时归为其他，占比以该项有值的安装数为分母。反馈不接收工具列表。
- 可选 `toolchains` 按[工具白名单](../internal/modules/profile/profile.go)发送一至四段数字版本。未安装、超时、未探测或无法规范化时省略对应字段，不接受 `none`、命令输出、路径和环境变量。浏览器及移动端不附带工具。检出率的分母是所选范围内上报过画像的安装实例数。
- 服务端从首次接收起按 24 小时窗口去重，设备名称、版本、组件版本、硬件或工具变化共用一次额外刷新机会。接收成功或已去重均返回 `204`。超过存储容量或限流返回 `429`，遵循 Retry-After。

## 意见反馈

`POST /api/v1/feedback` 仅限客户端项目，请求体最多 16 KiB。四个固定客户端项目必须带安装标识 `X-Device-ID`，禁止携带实例标识。最小示例为

```json
{"feedbackId":"00000000000000000000000000000010","category":"feature","content":"希望支持快捷切换项目。"}
```

- 每次主动提交生成新的 32 位小写十六进制 `feedbackId`。相同项目同编号同内容重试返回原 `201` 和 `{"feedbackId":"…"}`，内容或账号不一致返回 `409`。
- `category` 取 bug、feature、experience、performance 或 other。正文最多 4096 个 UTF-8 字节，联系方式可选且最多 128 字符。经用户确认后可带 [context 快照](../contracts/v1/feedback.json)，其中 `eventIds` 最多 5 个互异的本项目事件编号。仅支持在管理台按编号跳转。事件过期后可能无匹配结果。
- 关联账号需要 `telemetry`，服务端只从验签通过的凭据读取身份。换号时客户端取消提交，失败重试沿用原编号。
- Desktop 当前的 Transit Hub 登记与反馈报文、凭证和成功状态码不同。需在客户端单独适配并验证新旧版本并行后再切换，禁止仅改 baseUrl。

## 按日使用汇总

`POST /api/v1/usage` 与画像使用相同的身份、项目头和 4 KiB 限制，单独按每项目每分钟 600 次、每来源 60 次限流。请将 [usage.json](../contracts/v1/usage.json) 的 `day` 换成昨天的 UTC 日期。只接收最近 7 个已经结束的 UTC 日。安装标识随请求头发送，禁止在正文中附带身份、命令、参数、精确时刻或文本。

- 必填 `day`、`deploymentMode`、`version`、`os`、`launches` 和 `durationBucket`。启动计数可以为 0。时长分桶为 `<5m`、`5-30m`、`30m-2h`、`>2h`。
- 可选 `modules` 按[模块白名单](../internal/platform/modules.go)发送使用次数。可选 `tools` 仅接受 shell、file、browser、mcp、skill，可选 `funnel` 仅接受 check-update、download、apply-update。工具和漏斗条目须同时包含 `ok`、`fail`。所有计数为 0 到 100 万的整数。
- 工具可附带 `latency`。分桶为 `<1s`、`1-5s`、`5-30s`、`>30s`，总数必须等于该工具的成功数加失败数。未统计耗时直接省略。时长与耗时均将中间分界值归入后一桶，最后一桶严格大于上界。
- 首次接收与重试均为 `204`。同项目、同安装、同 UTC 日以首次成功的汇总为准。当天升级也只提交一份，可按当日最后运行版本归类。计数与去重同事务写入，超过容量或限流返回 `429`。
- 查询支持 `days=7|30|90|180`，默认 30，可选 `version`、`os`、`deploymentMode`。响应的 `from` 和 `to` 包含首尾两日。`bins` 中每项给出 `kind`、`key`、`events` 和 `deviceDays`。同一安装上报三天计三个安装日，模块采用率为使用该模块的安装日占全部安装日之比。工具成功率为成功次数占调用次数之比。

## 只读灰度与版本通道

`POST /api/v1/rollout` 发送 [rollout.json](../contracts/v1/rollout.json)，与使用汇总有相同的大小和独立限流。可额外发送每次新生成的 32 位小写十六进制随机 `nonce`，建议所有接收端使用。客户端需要 `X-Device-ID`，账号定向使用具备 `telemetry` 权限的登录 Access Token。账号只取验签后的 `sub`。服务项目使用 `X-Instance-ID` 和项目令牌，限独立 Linux。禁止携带管理会话和自报账号。

响应为 `200`，未发布时返回 `404`，未启用签名时返回 `503`。不要依据未验签的顶层字段执行任何操作。参见[可运行的 Node.js 验签函数](../contracts/v1/verify-rollout.mjs)。以下独立审计示例的 publicKey 由运维提供，body 与实际发送的 UTF-8 正文逐字节相同。

```js
import { verifyRollout } from "./verify-rollout.mjs"

const decision = verifyRollout(envelope, {
  publicKey, projectId, installationId, body, lastVersion
})
const enabled = decision.flags["new-work-panel"] === true
```

1. 将 `signedPayload` 和 `signature` 分别按标准 Base64 解码，用预置的 32 字节 Ed25519 公钥校验原始载荷字节。只解析通过验签的字节，切勿重排或重新序列化后验签。
2. 核对 `projectId` 等于请求头项目值。`requestHash` 为安装标识的 UTF-8 字节、一个零字节、原始请求体依次拼接后的 SHA-256 小写十六进制值。每次使用新 nonce 可将响应绑定到具体请求。
3. `evaluatedAt` 与 `expiresAt` 为 Unix 毫秒，有效期 15 分钟。按项目拒绝低于已接受版本的 `snapshotVersion`。回滚也使用更高的版本号。网络失败或验签失败时沿用仍有效的已验证配置，过期后使用本地默认值。
4. `flags` 只包含布尔值。仅当目标版本更新、规则命中、通道及 OS 和架构精确匹配时才返回 `release`。下载由用户决定，接收端仍需验证实际安装包的 SHA-256 和平台签名。服务器没有安装命令，也不托管安装包。

### 管理草稿和发布

全部 `/admin/rollout/*` 需要管理员会话和单个 `X-Project-ID`。先读 `status` 获得 `revision`，每次修改后重新读取。过期的修订号返回 `409`。单次管理写入上限 32 KiB。

- 保存时 PUT `{"key":"new-work-panel","revision":"…","value":{…}}` 至 `flags`，value 见 [flag.json](../contracts/v1/flag.json)。通道使用 `channels` 和 [channel.json](../contracts/v1/channel.json)，key 等于通道名。示例的 URL 和 SHA-256 仅为占位。删除时 DELETE 相同路径，正文只含 key 和 revision。
- 规则数量为 1 至 10，规则间取并集，单条规则内所有条件均须满足。`percent` 必填，0 至 100 的整数。按项目、开关或通道及安装标识稳定分组。最小和最大版本均包含边界。每条规则最多指定 100 个 subject。条目仅在后台可见。每个通道最多 15 个互异的系统和架构组合。
- POST `simulate` 时在拉取请求正文中追加 `revision`、测试用的 `deviceId` 和可选 `subject`。模拟只返回草稿命中结果，不改变线上内容。POST `publish` 或 `rollback` 时只传 `{"revision":"…"}`。发布成功后返回新版本、时间、操作人和回滚来源版本。回滚保留草稿。
- 发布快照和实际返回给安装实例的决策分别签名。客户端无法从决策中获取规则、内测名单或其他平台的安装包。管理审计只记录操作、目标和标识，不写入私钥、内测名单、模拟输入或更新说明。

## 桌面公告

仅用于名称为 desktop、环境为空的 client 项目。管理端使用数据库中的项目 ID，客户端用 desktop 和安装标识。管理与投递均禁止记录正文、账号名单、回执凭据或登录凭据。

- 管理员 `GET /admin/notices` 按编号倒序返回 items、more 和每条的 shown、confirmed 安装数。每页 50 条，下一页用末条 id 作为 before。时间均为 Unix 毫秒。撤回优先于按时间判断的状态。
- 管理员 `POST /admin/notices` 限 32 KiB。新建传 action=save 和 draft，更新及后续操作须传 id、revision，冲突返回 409。操作与脱敏审计同事务。
- draft 包含 title（120 字）、body（4000 字）、startsAt（0 表示立即）、endsAt 和 scope。all 不带 rule，targeted 使用灰度规则的 percent、os、minVersion、maxVersion、subjects，按交集匹配。比例 1 至 100，须至少一项实际限制，明确给出的名单不可为空。
- publish 锁定草稿，全量另须 confirmAll=true。test 只用指定 subject 生成独立的 15 分钟公告。两者缺签名密钥时返回 503，含账号条件还要求已配置遥测身份校验。同项目任意时刻含试发最多 20 条，含起点不含终点，超额返回 409。revoke 停止后续下发，已显示内容无法收回。
- 客户端 `POST /api/v1/notices` 复用灰度请求，必须带随机 nonce。仅凭符合遥测要求的访问令牌验出的 sub 匹配账号。工号归属不参与。无凭据只匹配非账号范围，401、403 禁止匿名重试。
- 无命中返回 204。有命中返回 200，按灰度方式核验 kid、签名、项目、安装与请求摘要，另核验 purpose=notices。签名最多有效 15 分钟，允许签发时间领先本机 60 秒。items 以生效、发布、编号降序返回，不附名单。
- 客户端 `POST /api/v1/notices/receipt` 不传登录凭据，传 id、receipt、event（shown 或 confirmed）。凭据绑定项目、公告、安装，签发后 24 小时内可补报。按安装去重，确认含展示。到期或撤回 30 天后归档汇总并删除明细。
- 两个客户端接口各限 4 KiB。每分钟查询按项目 600、来源 60 限流，回执分别为 1200 和 120。统计仅代表回报安装数，持续前台期间可能错过公告。

## 管理台接口

管理请求发送同源 JSON，受保护的接口需要登录 Cookie。问题、概览、画像、反馈和统计请求另传 `X-Project-ID`。写操作仅管理员可用，所有账号均可修改自己的密码并退出。响应直接返回 JSON 或 204。

| 请求 | 参数或行为 |
| --- | --- |
| `POST /admin/auth/login` | `username`、`password` |
| `GET /admin/auth/me`、`POST /admin/auth/logout` | 查询当前登录或退出 |
| `PUT /admin/auth/password` | `old`、`new`，更新后重新登录 |
| `GET /admin/projects` | 返回当前账号可见的项目，配置创建且尚未发放令牌的服务端项目带有 `tokenPending: true` |
| `POST /admin/projects` | `{"name":"worker","environment":"staging","kind":"service"}`，类型为 `service` 或 `client`。返回 `project` 和 `token` |
| `PUT /admin/projects/{id}` | `enabled` 控制接收。管理员发送 `{"issueToken":true}` 首次领取服务令牌，已领取返回 409。发送 `{"rotate":true}` 轮换并立即作废原令牌。两种操作互斥，明文只在签发时返回 |
| `GET /admin/users`、`POST /admin/users` | 列出或创建只读账号，创建时传 `username`、`password` 和 `project` 项目 ID |
| `DELETE /admin/users/{username}` | 撤销指定只读账号和会话 |
| `GET /admin/issues` | 支持 module、version、os、deploymentMode、host、authMode、accountRef、deviceRef、severity、status、eventId 及 page、pageSize，单页最多 100 项 |
| `GET /admin/issues/{id}` | 详情及最多 20 条样本，支持相同筛选条件，不传分页参数。用事件的 `deviceRef` 筛选同设备异常。匹配到有权查看的设备档案时，事件另含 `deviceLink.projectId` 和 `deviceLink.installationId`，用于打开设备详情。内嵌 WebClient 和 Platform 使用 Desktop 的设备档案。仅管理员可见 `deviceLink.deviceName` 和事件发生时由历史自报或 ID Token 关联的 `userId`、`userName`。绑定含开始、不含结束。名册身份在绑定后改写或没有唯一匹配时省略人员字段，不改变认证与统计 |
| `PUT /admin/issues/{id}` | `{"status":"resolved"}`，也可设置 open、investigating。修改覆盖该问题的所有版本 |
| `GET /admin/issues/{id}/accounts` | 管理员查看所有匹配事件的受影响账号，支持列表筛选和分页 |
| `POST /admin/report-accounts/search` | 管理员按 `{"search":"关键词"}` 搜索当前项目账号名称或主体，最多 20 项 |
| `GET /admin/issues/{id}/history` | 问题状态历史 |
| `GET /admin/stats/daily` | 全项目最近 180 个 UTC 日内的事件数、致命错误数和对应的认证子集 |
| `GET /admin/overview` | 当前项目近七天画像安装数和近七个 UTC 日异常、致命事件数。另有留存事件中未解决的致命问题数。仅管理员额外看到全部待处理反馈数和已发布且至少一条规则比例大于零的启用开关数 |
| `GET /admin/profiles/summary`、`/admin/profiles/toolchains`、`/admin/profiles/versions` | 画像分布、工具检出与每日版本统计，支持 days=7、30、90 和 deploymentMode。工具或日期内版本超过 12 个时合并尾部计数 |
| `GET /admin/feedback` | 管理员按项目查询。按 account（账号 ID 或姓名）、category、status、version、os、deploymentMode 和 page 筛选，每页 20 条 |
| `GET /admin/feedback/{id}`、`GET /admin/feedback/{id}/history` | 管理员查看本项目反馈详情和最近 100 次状态变化 |
| `PUT /admin/feedback/{id}` | 管理员提交 `{"status":"planned"}`，状态取 open、triaged、planned、resolved、closed，重复设置相同状态不产生历史 |
| `GET /admin/usage/summary`、`GET /admin/usage/modules` | 本项目使用汇总或仅模块与安装日，详见上文 |
| `GET /admin/rollout/status`、`GET /admin/rollout/key` | 管理员查看草稿、线上配置、最近 50 次发布和修订号，或查看 publicKey 和 jwk |
| `GET /admin/rollout/quality?version=0.6.0` | 本项目近 30 天保留的该版本异常数、致命异常数和有对应版本快照的反馈数 |
| `GET /admin/rollout/flags`、`GET /admin/rollout/channels` | 开关或通道草稿列表。相同路径支持 PUT 保存和 DELETE 删除 |
| `POST /admin/rollout/simulate`、`POST /admin/rollout/publish`、`POST /admin/rollout/rollback` | 模拟草稿、发布全部草稿或恢复上一版。仅管理员可用 |
| `GET /admin/audit` | 仅管理员，跨项目倒序查看管理变更，每页 50 条。传上页末条 seq 作为 before 查询下一页 |
| `GET /healthz` | 无需登录，检查服务和目录数据库连接 |

`authMode` 取 `anonymous` 或 `authenticated`，省略表示全部。`accountRef` 为搜索结果或账号列表返回的 `ref`，仅管理员可用。两个筛选项只用于客户端项目。只读成员能查看分类和去重数量，无法读取账号字段。

异常详情关联已实施。隔离库验证了同设备换人、迟到事件、名册改写与只读权限，`go test -race ./...` 和 `go vet ./...` 通过。未验证生产名册。
