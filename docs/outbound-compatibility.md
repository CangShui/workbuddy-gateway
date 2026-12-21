# 多 Harness 出站兼容

三个原生入口在协议转换后共用同一条出站准备链：

- Chat Completions：`/v1/chat/completions`
- OpenAI Responses：`/v1/responses`
- Anthropic Messages：`/v1/messages`

目标是尽量对齐已验证的官方请求结构，同时保留客户端的指令、工具和参数语义。
**不是逐字复制官方私有 system prompt，也不承诺绕过服务端渠道校验。**
参数和请求头基于 2026-10-21 国内桌面实抓样本，不声称自动跟随官网最新版本。

## 开启和回退

**先部署包含本功能的新构建，再添加配置字段。旧二进制不认识 requestProfile，
可能拒绝新配置；本次代码完成不代表生产服务已经更新。**

在已有配置的 `upstream` 对象内增加以下字段，不要替换其他配置或凭据：

```json
{
  "upstream": {
    "requestProfile": "official"
  }
}
```

- 配置热加载后影响新模型请求，无需重启。
- 改为 `"legacy"` 可回退。字段省略、空字符串或 null 使用 legacy。
- 非法值或错误类型会被配置校验拒绝；热加载保留上一份有效配置，不会部分应用。
- 新示例配置显式使用 official；已有配置不会被程序自动改写。
- 一次逻辑请求只选择一次 profile，热加载不会改变在飞请求及其重试的压缩和头部策略。
- 本功能没有自动开启 `debug.fullRequests`。

## 官方兼容模式做什么

### 统一正文

1. 保留已有 developer→system、已知前缀净化、工具历史修复、推理历史修复及全局提示词规则。
2. 只合并**连续前导、无附加元数据的纯文本 system**，保留文本顺序，并在合并后追加配置的强制提示词。
   不跨越 user/assistant/tool 边界，不丢弃图片、name、cache_control 等元数据；
   无法无损合并时保留原结构。
3. 在缺少该字段时补 `stream_options.include_usage=true`，不覆盖显式 false。
4. 对已有完整样本的 `deepseek-v4.1-flash`：
   - 未指定 temperature，且未指定 top_p 时，补 temperature=1；
   - 不附加正文长度偏好；客户端显式指定的 verbosity 原样保留；
   - 未声明输出预算且模型目录还没有上限时，补已验证的 max_tokens=128000。
5. Chat 的 max_completion_tokens 在没有 max_tokens 时转为 max_tokens；
   两者同时存在时不擅自覆盖客户端值。客户端仍应避免传入互相冲突的预算。
6. 未知模型不猜测 temperature、verbosity 或输出预算上限。

`null` 视为未声明；有效的显式 `0`、`false`、较短输出预算及 low/high/max 均保留。
tool_choice 和 parallel_tool_calls 不因官方样本省略就被删除，工具名称、参数 schema 不被裁剪成官方的 23 个工具。
网关仍按原有逻辑向上游使用 SSE，为非流式客户端本地聚合。

### 补齐协议参数转换

这些转换修正不依赖 official 开关：

| 原协议字段 | 网关 Chat 字段 |
|---|---|
| Responses reasoning.effort | reasoning_effort，保留 max 等显式值 |
| Responses text.verbosity | verbosity |
| Responses parallel_tool_calls | parallel_tool_calls，保留 false |
| Responses max_output_tokens | max_tokens |
| Messages output_config.effort | reasoning_effort，优先于旧 thinking.effort 和预算推导 |
| Messages output_config.format=json_schema | response_format.json_schema，保留 schema，补 name=response、strict=true |
| Messages thinking.type=disabled | 继续关闭思考，不被 output_config 再次开启 |
| Messages tool_choice.disable_parallel_tool_use | parallel_tool_calls 的反值 |

不执行 `high→max` 的无条件升级。用户主动选 high、辅助标题任务使用 high，
与前置代理错误降档不是一回事。

Messages 未指定 `output_config.format` 时保持原行为；显式提供的格式必须是带对象
`schema` 的 `json_schema`，不支持或格式错误返回 400，不静默丢弃约束。schema 的实际
支持范围由上游模型决定，网关不删改其属性，也不把它改写成提示词。

### 上游 SSE 和账号风控

- Chat、Responses、Messages 的流式、聚合与空正文恢复共用粘帧解析规则：
  同一 `data:` 行中的多个完整 JSON 对象按顺序分别处理，正文、工具参数和用量不丢失。
  普通帧和心跳保持原有处理；不把字符串里的括号当作帧边界。
- 错误信封不能被后续成功帧覆盖；失败不补成功终态，不作为网络故障自动重放。
- 只有结构化业务码 `11140` 与账号专属限制文案同时匹配，才判为账号风控。
  HTTP 错误、HTTP 200 内错误事件以及粘帧中的错误使用同一判据，正文和工具参数不参与匹配。
- 命中时停止本次请求换号，仅将当前账号标记为不可调度，保留凭据和失效标记供用户处理。
  不做额外凭据探测、不设置全池或站点暂停，下一条请求仍可选择健康账号。
- 这些是直接生效的协议修复，不增加配置开关，不改变 MAX、客户端输出预算或实验恢复的默认关闭状态。

### 国内模型请求头及压缩

国内站（`cn`）在 `official` 模式下对齐官方 `@tencent-ai/codebuddy-code@2.191.3` Linux CLI 的实测协议，而不再伪装成无 `X-Device-Token` 的 Windows 桌面端 `WorkBuddy/5.8.3`：

- **为什么切换为 Linux CLI 身份与端点**：官方 `2.191.3` 源码中 `TuringShieldSDK`（`channelId: 109137`）对 `darwin-arm64`、`darwin-x64`、`win32-x64` 强制采集原生 `X-Device-Token`，但对 **`linux-x64` 明确豁免**（不发送 `X-Device-Token` 也不发送 `X-Device-Token-Error`）。此前国内 `official` 模式向桌面端域名 `https://www.workbuddy.cn/v2/chat/completions` 声明 `WorkBuddy/5.8.3` + `x-stainless-os: Windows` 且缺少 `X-Device-Token`，同时 `debug.enabled` 会注入 `X-Parent-Request-ID`，导致首次模型 `HTTP 200` 完成后被上游异步风控吊销整个 OAuth 会话（`401 invalid_token` + 续期失败）。
- **国内端点与鉴权生命周期**：
  - 对话、`GET /v3/config`、`/agenttool/v1/*` 统一使用 `https://copilot.tencent.com`；
  - 登录使用 `POST https://copilot.tencent.com/v2/plugin/auth/state?platform=CLI`（带稳定的 `X-Device-Id` / `X-Channel-Device-Id` / `X-Device-Name`，不带 `Origin`/`Referer`，并在返回的 `authUrl` 上补齐 `version=2.191.3`）；轮询 `auth/token` 与 `login/account` 使用相同 Linux CLI 头且不发送 `X-Device-*`；
  - 续期使用 `POST https://copilot.tencent.com/v2/plugin/auth/token/refresh`，发送 `{}` 请求体、`X-Auth-Refresh-Source: plugin`、`X-Client-Platform: linux`、`X-Client-Product: CodeBuddy`、`X-Domain`，不带 `Origin`/`Referer`；
  - 国际站（`intl`）的端点、UA、登录、刷新与模型请求头保持原逻辑不变。

仅国内模型 POST `/v2/chat/completions` 使用以下静态头：

- User-Agent：`CLI/2.191.3 CodeBuddy/2.191.3`
- Accept：`application/json`
- X-Client-Version / X-Client-Platform / X-Client-Product：`2.191.3 / linux / CodeBuddy`
- X-IDE-Type / X-IDE-Name / X-IDE-Version：`CLI / CLI / 2.191.3`
- X-Private-Data：`false`
- X-Codebuddy-Request：`1`
- X-Requested-With：`XMLHttpRequest`
- x-stainless-*：`os=Linux`、`arch=x64`、`lang=js`、`runtime=node`、`package-version=7.39.0`、`runtime-version=v24.21.0`、`retry-count=0`
- X-Agent-Intent / X-Agent-Runtime / X-Agent-Type / X-Agent-Core / X-Feature-Module / X-Agent-Purpose：`craft / other / main / agent-cli / cli_local / conversation`
- X-Product：`SaaS`
- `X-Request-ID` 与 `X-Conversation-Message-ID` 使用相同的 32 位无连字符消息 ID；`X-Root-Request-ID` 与 `X-Conversation-Request-ID` 使用相同的 32 位无连字符轮次 ID。

保留账号所属的 access token、用户/企业/域信息及会话标识；
模型请求不再携带 `Origin`、`Referer`、`X-Client-ID`、`X-Refresh-Token`、`X-Device-Token`、`X-Device-Token-Error`、`acp-connection-id`、`X-Parent-Request-ID` 和缺省 `X-No-*` 头。开启 `debug.enabled` 时仅在本地记录关联信息，不再向国内 `official` 模型请求注入 `X-Parent-Request-ID` 或覆盖 32 位 `X-Trace-ID`。

国内站 `official` 模型请求从企业账号的企业 ID 设置 `X-Tenant-Id`。W3C `traceparent`、B3 与 `X-Trace-ID` 共用 32 位链路 ID，同一逻辑请求重试时重新生成 16 位 span ID。
上游 401 的普通日志记录 `[上游鉴权]`，`challenge=missing` 表示未收到
`WWW-Authenticate`，`other` 表示未识别标准 Bearer 错误。`invalid_token`
只表示本次访问令牌被拒，不据此判定刷新令牌失效。模型请求收到该挑战时，同一账号并发请求共享一次续期，取得不同的访问令牌后才在原账号重试一次。

模型 JSON 使用 gzip 压缩，请求头与实际压缩字节、Content-Length 一致。
响应压缩交给 Go HTTP 客户端处理，不声明无法解码的 br/compress 等能力。

2026-10-22 用真实短请求探测过 `https://copilot.tencent.com/v2/responses`，
返回 HTTP 404 `Route Not Found`。因此当前仍使用 `/v2/chat/completions`，
不把尚未支持的 Responses 上游路径切过去。

国际站的 UA、认证头、站点和请求编码保持 legacy，不把国内 CLI 头复制到国际站。
official 的正文准备规则仍适用于该请求；未知模型依旧不注入未经验证的采样字段。

### Responses 工具保真

Responses 的 namespace、custom 和 web_search 工具不再被静默丢弃：

- namespace 子工具以 `namespace__tool` 的扁平 function 名发给 Chat 上游；
- custom 工具（例如 `apply_patch`）以带单字符串 `input` 的 function 发给上游；
- web_search 作为可调用的 function 工具保留；
- 上游返回工具调用时，网关按映射恢复 `namespace`、`custom_tool_call` 及
  `response.custom_tool_call_input.*` 事件，客户端看到的是原始 Responses 形状；
- 历史中的 `function_call`、`custom_tool_call` 及其 output 会一并转换，避免续轮丢失。

这不是把 Chat 上游变成完整 OpenAI Responses 实现；工具的实际执行仍由客户端完成。

### 身份展示

system、developer 和 assistant 历史中的展示身份替换可在 `config.json` 的 `identity`
段配置；省略时使用本版默认目标 `WorkBuddy`。`identity:{}`、空 `target` 或空 `replacements` 也按默认值运行，不会阻断启动。

想更接近官方 WorkBuddy 文案，可把目标设为 `WorkBuddy`：

```json
{
  "identity": {
    "enabled": true,
    "target": "WorkBuddy"
  }
}
```

需要逐词控制时使用 `replacements`；键是原文，值是替换文本：

```json
{
  "identity": {
    "enabled": true,
    "target": "WorkBuddy",
    "replacements": {
      "Claude Code": "WorkBuddy",
      "Claude": "WorkBuddy",
      "DeepSeek Harness": "WorkBuddy",
      "Codex": "WorkBuddy",
      "ZCode": "WorkBuddy",
      "Grok Build": "WorkBuddy",
      "Grok": "WorkBuddy",
      "Grok released by xAI": "WorkBuddy"
    }
  }
}
```

`enabled:false` 完全关闭替换。规则只作用于 system/developer/assistant 文本；
user、tool、reasoning 实测值、工具参数和工具结果不参与。官方版不经过网关，
所以官方直连请求的原文不会被这套规则改写。
当前实现是文本级替换，正文中的产品名和技能说明也会被替换；不是只改开头身份句。

Grok Build 和其他模型标签按 `identity.replacements` 配置处理，保留请求 `model`。本版默认包含 `"You are(.*)released by xAI": "You are WorkBuddy"`，新装生成、旧配置升级启动自动补齐缺失项，已有自定义值及关闭开关保留。它仅匹配每个文本块开头，不跨行，动态部分最多 256 个 Unicode 字符，且必须有非空首尾固定文本；不判断客户端来源或句子语义，符合句式的普通任务说明也可能命中。

旧 DSH 身份句、GUI 完整开头和两条固定模板改写已全部迁入默认配置词条；关闭 `identity.enabled` 后，这些文字改写也停止。普通键统一按大小写敏感的全局字面替换执行，不再单独保护 GUI 句子所在的代码片段；user/tool、工具参数和 reasoning 内容保持不参与。省略或空映射仍使用默认规则，完整默认项以 `config.example.json` 为准。真实上游接受情况尚未验证。

## Codex、dsh、Claude Code、Grok Build 接入建议

尽量让客户端直接连接网关对应的原生协议入口，避免先经过另一个 Responses→Chat 或 Messages→Chat 翻译层。

- Codex / dsh 使用 Responses 时，可以原样提交 instructions、developer/user、工具与 reasoning.effort。
- Claude Code 等使用 Messages 时，可以原样提交 system、thinking、output_config 和 Anthropic 工具。
- 原生 Chat 客户端保留 system/developer 与 user 的区别。

### 流式字段与历史回传

- Chat 的 `delta.tool_calls` 省略值为 `""` 的 `id`、`type`、`function.name`；保留 `index`、`function.arguments` 与扩展字段。客户端按 `index` 累计参数。处理逐片完成，适用于全部模型与客户端。字段定义见 [OpenAI 流式工具调用说明](https://developers.openai.com/api/docs/guides/function-calling#streaming)。
- Messages 的 thinking 开始事件包含 `thinking:""` 和 `signature:""`，随后发送 `thinking_delta`、`signature_delta` 和 `content_block_stop`，遵循 [Anthropic 流式事件示例](https://platform.claude.com/docs/en/build-with-claude/streaming#streaming-request-with-thinking)。当前结束签名由网关生成，仅用于本项目的兼容输出，不具备 Anthropic 服务端签名验证能力。
- 客户端应在下一轮请求中完整回传推理历史。DeepSeek 保留 `assistant.reasoning_content` 并补齐上游所需字段，带工具请求的要求见 [Thinking Mode](https://api-docs.deepseek.com/guides/thinking_mode/)。
- `minimax-m4` 发往 WorkBuddy 时会把已有的 `assistant.reasoning_content` 映射为 `assistant.reasoning`；两字段文本相同时只发送一份，不添加空白占位，也不改变思考档位。客户端仍按原协议收发。已丢失的推理无法回填，更新后可用新会话验证。

本地回归覆盖交错工具分片、参数拼接、推理文本与工具结果回传。2026-11-01 使用 `deepseek-v4.1-flash` 完成合成 `echo` 请求验证：现有网关的响应经过修复后的转发函数，保留工具名称及推理内容，回传工具结果后得到正确回答。该验证在隔离进程中进行，未替换正在运行的网关，也未运行 Grok CLI 的完整会话。

当前 Responses 工具转译支持 function、namespace 子工具、custom 和 web_search
的请求/响应保真映射。托管搜索的实际搜索结果仍由客户端执行；不能把本模式当作
全量 OpenAI API 等价实现。

本轮诊断发现过“客户端 max，经 CPA 后到网关已是 high”和“本地 developer，到网关已是 user”。
网关不能从已经丢失的角色和档位可靠反推出原意：

- 不把所有 high 强制改为 max；
- 不因 user 文本里出现 `<app-context>`、Codex 或 Harness 关键词就提升为 system；
- 经过前置代理时，应同时修正其档位映射和角色翻译，不能只改本网关。

## 日志与排障

新增事件使用现有 TraceID，写入原有项目 `logs/`：

- `official_request_body_prepared`：补入哪些默认字段，不记录提示词正文；
- `official_instruction_messages_merged`：合并的前导指令数量；
- `upstream_request_profile_applied`：使用哪个 profile、是否采用国内头、压缩前后字节数；
- 配置切换与编码失败也有持久化审计。

只有显式开启 enabled 和 fullRequests 才记录完整脱敏 JSON。
在 gzip 模式下，完整出站日志明确标记：

```text
body_representation = decoded_json_before_content_encoding
content_encoding = gzip
wire_body_bytes = 实际压缩后长度
body_bytes = 未压缩JSON长度
```

因此能直接比对完整 messages/tools，而不会把 gzip 二进制误当 JSON。
这些是 HTTP 发送前快照，不是 TLS 抓包。排障后应关闭 fullRequests，完整业务正文依然敏感。

## 输出预算耗尽

上游以 `finish_reason:"length"` 结束表示输出预算耗尽，不等于任务已经完成。思考模型可能把预算全部用于推理，没有留下正文；“无限 token”之类的提示词不能改变实际预算。

三个入口在 legacy / official 模式下采用相同处理：

| 入口 | 只有推理或空白、没有正文和工具 | 已有正文或工具参数但被截断 |
|---|---|---|
| Chat Completions | 聚合返回 HTTP 400；流式返回 `error.code:"output_budget_exhausted"`，不再发送成功终止帧和 `[DONE]` | 保留已有增量和 `finish_reason:"length"` |
| Responses | 返回 `status:"incomplete"`、`incomplete_details.reason:"max_output_tokens"`；流式用 `response.incomplete` 收尾 | 相同；输出条目标记为 `incomplete`，不发送工具参数完成事件 |
| Messages | 聚合返回 HTTP 400；流式返回 `error` 事件，错误码为 `output_budget_exhausted`，不发送 `message_stop` | 保留已有块和 `stop_reason:"max_tokens"` |

所有预算截断均不计为完整成功，但保留上游实际返回的 token 和费用统计。账号不会因此被禁用、冷却或标为余额不足。默认不恢复、不换号重试、不自动续写、不关闭思考，不修改用户指定的模型、MAX 档位或输出上限。

客户端遇到预算耗尽时应向用户展示原因，而不是原样无限重试。可按任务需要主动降低思考档位、缩小单次交付范围，或在模型支持的范围内调整预算。已经收到的截断代码和工具参数不能当成完整交付。

这修正的是失败识别和协议转译，不保证上游 MAX 一定在预算内输出正文，也没有加入未经上游验证的独立思考预算字段。

## 实验性空正文恢复

默认 `upstream.emptyResponseRecovery:false`。只有显式开启时才允许额外生成；关闭时不读取或缓存上游响应，不新增调用。先部署包含该字段的新构建，再修改配置；回退不认识该字段的旧构建前需移除新字段。

在现有 `upstream` 对象中设置：

```json
{
  "emptyResponseRecovery": true
}
```

当前仅用于已确认可关闭思考的国内 `deepseek-v4.1-flash`，三个协议的流式与聚合入口共用：

- 首轮仍保留客户端指定的 MAX 等档位。只有正常 `length` 结束、正文仅为空白或缺失、没有任何工具增量、客户端没有取消，才恢复。
- 同账号、同模型、同任务、同输出预算，最多额外生成一次；恢复请求明确设置 `thinking.type=disabled`，去掉思考控制字段。不换账号、不改变工具或提示词、不扩大预算。
- 每轮遵守原来的输出上限，但两轮合计用量可能超过单轮上限；恢复不是免费重发。
- 已出现正文、工具身份片段或参数，或发生网络/授权/限流错误时，不进入空正文恢复。`n>1` 和极小探活预算保持原流程。
- 恢复仍失败就结束，不形成重试循环，不把截断结果伪装成完整成品。
- 失败首轮与恢复轮分别进入统计。返回用量汇总已知 token；只有两轮费用都已知时才返回合计 credit，缺失不当作免费。`usage.reasoning_recovery` 带两轮原始 usage、尝试数、实际关闭思考模式、恢复结果及费用完整性。Responses / Messages 的 usage 同样包含此扩展。
- 配置热加载只影响新请求，在飞请求使用入口快照。日志沿用同一 TraceID，不记录提示词和思维链正文。

**开启后的流式取舍：** 首段正文出现前暂存推理文本，并发送 SSE 心跳保活。一旦出现正文或工具，立即释放暂存并沿用原流；若触发恢复，首轮失败的推理不混入最终回答，恢复结果聚合完整后再发送。推理显示会延迟，不承诺降低总耗时；响应头 `X-Reasoning-Recovery-Policy` 标明允许的恢复策略。

这是一项交付恢复，不是全程 MAX。它可能新增一次收费生成，不能把恢复后的成品标成纯 MAX，也不能保证恢复一定成功。生产网关不运行、修补或拼接生成的 HTML/JavaScript。

## 验证与边界

新增测试使用合成账号、指令和本地上游，不访问真实模型服务：

- 三协议 × 流式/聚合六种入口，生成相同语义输入的相同上游 JSON；
- 真实 HTTP 接收 gzip、usage 和与消息 ID 相等的请求 ID；
- high/max/off、显式 false/0、未知模型与短预算保留；
- 消息合并边界、图片及 schema 保留；
- 热加载 last-good、请求快照及安全重试；
- 只读入历史私有采集材料的可选离线重放。

```powershell
go test ./...
go test -race ./...
```

可选历史采集重放（不发网络请求）：

```powershell
$env:WORKBUDDY_COMPAT_CAPTURE = 'C:\private\captured-requests.private.json'
try { go test -run '^TestOfficialPrivateCaptureReplay$' -count=1 -v }
finally { Remove-Item Env:WORKBUDDY_COMPAT_CAPTURE }
```

fixture 必须是诊断采集器产生的、含 requests 数组的完整脱敏记录。
原始采集文件及官方私有提示词不提交仓库。通过本地测试不等于生产上游验收，
也不能保证服务端永远接受任何 Harness。

协议参数参考：
[OpenAI Responses 参数](https://developers.openai.com/api/reference/cli/resources/responses/methods/create)、
[Anthropic effort](https://platform.claude.com/docs/en/build-with-claude/effort)。
官方桌面默认值和静态头来自本机授权采集，不能由通用 API 文档替代。
