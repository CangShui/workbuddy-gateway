# WorkBuddy Local Gateway

纯 Go、零 CGO 依赖的跨平台单二进制网关，支持国内站与国际站、多账号调度、OpenAI / Anthropic 协议及可选网页控制台。

## 账号池手动签到

点击黄色「未签」按钮即可手动签到，绿色「已签」仅展示结果。手动与自动签到共用当天的次数和状态文件，沿用管理接口鉴权，无新增依赖。验收覆盖重复点击、已签保护、跨日和执行结果刷新。

## v1.14.51 国际站自动签到

服务运行期间新增的国内站或国际站个人账号，若当天尚未尝试签到，入池后在下一轮检查立即尝试，无需等待早晨窗口。沿用现有状态文件和每日次数限制，不增加依赖。验收覆盖早晚新增、重复凭据、重启和跨日。

国际站个人账号已纳入每日自动签到，与国内站个人账号共用同一套调度逻辑与先落盘占位保护；企业账号继续跳过。

- **时间口径与国内站完全一致**：首次计划为北京时间（UTC+8）`08:00–09:30` 独立随机，失败仅在 `09:30–10:00` 重试一次，`08:00` 后启动只补签当天待签且未尝试账号、每个账号间隔至少 1 分钟；跨日按北京时间零点计算，不按国际站所在地区或服务器本地时区换算。
- 国际站先 `POST /billing/meter/checkin-activity-status` 查询活动状态，仅当活动开放且今日未签时才 `POST /v2/billing/meter/daily-checkin` 领取一次。上游明确已签或已领取按「已签」处理；活动未开放记为「未签」且不领取、不重试；领取响应 `credit_delayed=true` 仍记为已签，积分到账由上游完成。
- 每个账号每天最多一次首次尝试与一次失败重试；启动补签仍至少间隔一分钟。国际站只做每日签到，不模拟聊天或完成活跃任务；自然月累计 3/7/14 天阶梯奖励由上游随当天签到自动发放。
- 账号池「签到」列同时显示国内站与国际站个人账号的当天状态，企业账号显示 `—`。详见[使用手册](docs/user-guide.md)。

本版沿用现有依赖，已通过 Go 和 Node.js 回归测试。请先查阅[官方活动规则](https://www.workbuddy.ai/docs/zh/workbuddy/check-in-credits)。官方提供桌面客户端签到入口，并限制使用脚本或接口刷取奖励。违规可能导致奖励被追回或账号受限。

## v1.14.50

本版更新模型目录、账号调度和统计展示。沿用 Go 和 Node.js 测试流程，使用 build.ps1 构建 Windows、Linux、macOS 共 9 个目标。发布包附带构建清单和 SHA256SUMS 校验文件。

## 积分显示

网页和终端积分最多显示两位小数，整数不补零。只格式化展示文本，保留统计、接口与调度的原始精度。账号池、统计和终端输出已通过 Node.js 和 Go 测试。

## 网页账号池

移除「上次续期」「续期失败」两列，保留后台续期和日志。现有 Go 和 Node.js 测试通过，表头、数据行及空表统一为 14 列。已部署并核对线上资源。

## 收费模型调度

免费站点不可用或两站收费时，连续选择当前可用收费候选中剩余积分最高者。沿用名单、冷却和额度分级，结合最近额度查询与后续实际消费估算调度余额，无新增依赖。余额反超、同分轮询、双向站点回退和冷却恢复已通过本地测试。

## Codex 在线模型目录

`GET /v1/models` 返回标准 OpenAI `data` 列表。`GET /v1/codex/models` 返回 Codex 原生 `models` 目录。两份列表使用现有模型缓存和过滤规则，模型 ID 一致，禁用模型从两份列表隐藏。WorkBuddy 的 Codex 供应商应将 `model_catalog_url` 指向 `/v1/codex/models`。

在 Codex 的 WorkBuddy 供应商配置中设置完整的目录 URL。例如，网关在本机使用默认端口时，填写 `model_catalog_url = "http://127.0.0.1:8317/v1/codex/models"`。

## 令牌续期核对

刷新成功表示网关已接收上游返回的令牌并写回凭据。访问令牌与刷新令牌的到期时间分别比较，只有到期时间确实推后才能确认延长。通过本地模拟上游测试检查续期结果，无需新增依赖。

## 连续添加账号

账号池扫码登录成功后，表单保留所选站点，清除旧二维码，并自动填入凭据目录中第一个可用的 `workbuddyN.json`。可直接再次点击「获取登录接口」。沿用现有命名规则和同名保护，无需额外配置。

## 首页模型冷却告警

「首页 → 运行状态 → 账号日志告警」会显示账号下的单个模型冷却：每条告警标明具体模型，直接显示冷却截止时间（`YYYY-MM-DD HH:mm:ss`，北京时间 UTC+8），级别为最低级「提示」。账号停用告警为「注意」级别。冷却结束或账号恢复后告警自动消失，不影响其他模型的调度。

## 用量统计

统计范围下拉框按统计 ID 区分当前账号和历史档案。已移除账号显示「已删除 · 站点 · 短 ID」并置底，保留历史查询。复用账号池与统计缓存，无新增依赖。同名凭据复用、缓存刷新和选中状态测试已通过。

「总剩余积分」位于总消耗 Token 和总消耗积分之间，按统计范围汇总当前账号池最近一次查询到的余额。可选全局、国内站、国际站或单个账号。日期和模型只筛选历史用量。余额复用已有额度查询结果，无需额外配置或上游请求。

在「用量与性能」中选择模型，可与站点、账号和日期组合查询。默认显示全部模型。管理接口 `GET /admin/api/stats` 支持可选参数 `model`，按完整模型 ID 匹配。候选项来自当前统计范围内已有的调用记录，无需新增存储或依赖。摘要、趋势和排名使用相同的筛选条件。

总览按服务器查询时间汇总用量，未来时段留空，小时浮层显示完整日期和 UTC+8。小时、日、周、月均支持查询连续一年，含起止日期。全年按小时查询时，平年有 8,760 个时间点，闰年有 8,784 个。

模型目录和用量统计已通过 Go 和 Node.js 回归测试。测试入口见[测试说明](tests/README.md)。本地 `Doc/` 用于记录施工过程和环境相关的验收结果。

## 快速开始

需要 `go.mod` 声明的 Go 1.26.5 或更新工具链。在项目根目录执行：

```bash
go build -o workbuddy-gateway .
./workbuddy-gateway login
./workbuddy-gateway serve -webui
```

Windows 可使用 `.\workbuddy-gateway.exe`。管理端口默认 `8316`，模型 API 默认 `8317`。

- 首次启动会在工作目录生成完整的默认 `config.json`；旧配置自动补齐缺失的 `identity`、`concurrent` 配置，并补入默认的 `workspace root → workspace base`、`are paths the user → are paths that the user` 兼容替换，已有自定义值不覆盖。默认单账号模型并发 `4`，全局不限；修改 `concurrent.MaxAcc/MaxGlobal` 可热加载。
- v1.14.43 将旧 DSH 身份句、GUI 描述及固定模板改写统一写入 `identity.replacements`，并默认加入 `"You are(.*)released by xAI": "You are WorkBuddy"`；新装生成、旧版升级启动补齐缺失项，已有值及 `enabled:false` 保留。共 15 条默认规则；首位通配限制单行、动态部分最多 256 字符，不判断客户端品牌。规则、开关和目标修改均可热加载。
- **响应身份还原仍是实验功能，默认关闭**：`identity.responseRestore: false`。新装和升级启动会将缺失开关写为 `false`，不会自动开启。手动开启后，仅依据明确且唯一的客户端身份声明还原响应正文及推理文本，保留 URL、文件路径和工具参数；关闭时保持原响应转发行为。
- **后台价格探测默认关闭**，只有显式传入 `-allow-price-probes` 才开启；主动生成请求可能消耗积分。
- 网页配置页支持风险确认后的完整 JSON 编辑；API/Web 监听端口修改可热切换，已有连接与流继续完成。新端口被占用或配置无法应用时保留旧运行状态；显式 `-port` 仍优先于配置文件。
- `config.json` 和账号凭据含敏感信息，已由 Git 忽略，不要公开分享。
- 多 Harness 可使用 `upstream.requestProfile: "official"` 开启统一出站兼容；旧配置省略该项保持原行为。见[出站兼容说明](docs/outbound-compatibility.md)。
- 输出预算耗尽不再记为完整成功：Responses 返回 `incomplete`；Chat / Messages 对无正文、无工具调用的预算截断返回 `output_budget_exhausted`。实测费用仍保留，默认不自动重试或关闭思考。见[预算耗尽说明](docs/outbound-compatibility.md#输出预算耗尽)。
- **空正文恢复是实验功能，默认关闭**：`upstream.emptyResponseRecovery:false`。开启后，国内 `deepseek-v4.1-flash` 的思考空回复可在同账号、同模型、同预算下关闭思考重发一次，可能额外计费；已有正文或工具不重放。初装及升级补齐缺失开关为 `false`，已有值保留。见[恢复行为与费用](docs/outbound-compatibility.md#实验性空正文恢复)。
- 日志脱敏替换器按秘密词表缓存，新秘密注册后重建，重复注册复用；旧令牌继续受保护，不淘汰秘密、不裁剪历史统计。脱敏规则与诊断内容保持原有语义。

## 文档

| 内容 | 位置 |
|---|---|
| 完整使用手册、配置、客户端接入与部署 | [docs/user-guide.md](docs/user-guide.md) |
| 目录职责与命名约定 | [docs/project-layout.md](docs/project-layout.md) |
| 贡献者及方案署名 | [docs/contributors.md](docs/contributors.md) |
| 测试入口与说明 | [tests/README.md](tests/README.md) |
| 多 Harness 出站对齐、协议参数与兼容边界 | [docs/outbound-compatibility.md](docs/outbound-compatibility.md) |
| DSH 历史回放、GUI 环境句与 11128 兼容说明 | [docs/11128-dsh-history.md](docs/11128-dsh-history.md) |

## 构建与测试

```bash
go vet ./...
go test ./...
```

PowerShell：

```powershell
.\scripts\test.ps1                 # Go、网页和构建脚本回归
.\build.ps1                       # 校验并构建全部 9 个平台/架构目标
.\build.ps1 -Only linux -Architecture amd64
```

Go 单元测试保持与 `package main` 源码同目录，以保留私有函数测试和标准 `go test ./...` 行为；它们不进入生产构建。独立网页与构建脚本测试集中在 `tests/`。完整文档集中在 `docs/`，根目录保留构建入口与配置示例。

本项目仅用于个人学习与技术研究，请遵守上游服务条款。完整安全提示与免责声明见[使用手册](docs/user-guide.md#安全提示)。
