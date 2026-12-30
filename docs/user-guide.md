# WorkBuddy Local Gateway

> 返回[项目首页](../README.md) · [目录与命名约定](project-layout.md) · [测试说明](../tests/README.md)
>
> 本文是完整使用手册。以下源码构建和测试命令均在项目根目录执行，而不是在 `docs/` 内执行。

<img width="2836" height="1858" alt="image" src="https://github.com/user-attachments/assets/ed6a66cf-9e3d-47f9-bfe8-ec4895a10a07" />


<img width="917" height="754" alt="image" src="https://github.com/user-attachments/assets/7dcfc461-1357-4991-9565-279047687898" />


基于腾讯 **CodeBuddy** 协议开发的**纯 Go、零 CGO 依赖、跨平台单二进制**本地 AI 代理网关。默认无 Web UI，全部通过命令行（CLI）完成登录、凭据续期与服务控制；可选开启网页管理台（`-webui`，见下文）。

**v1.14.0**：新增配置热生效、全局账号与模型网页开关、凭据 JSON 编辑、端口设置及日志保留/清理。旧配置缺省日志保留天数时不自动删除。请先升级二进制，再添加新增配置字段。

**v1.14.1**：网页凭据页已移除，新增只读定时任务时间页；执行记录来自现有后端日志，无新增调度模块。高频任务日志按分钟汇总，状态变化即时记录。

**v1.14.38**：网页运行状态与告警行紧凑展示，完整告警改为悬浮/触摸详情；日志最新行置顶，标签栏等分且在超 4K 屏幕封顶。CLI 账号表按内容收紧列宽。API/Web 端口支持热切换，保留已有连接与流；端口绑定或调试日志准备失败时保留旧运行状态，并修复状态查询与端口更新之间的数据竞态。

**v1.14.39**：网页轮询按稳定键复用账号/模型行，仅更新变化的单元格；相同统计数据复用图表。操作结果改为不挤动页面的浮层，修复深色主题成功提示变红及提示被无关轮询立即清除的问题。

**v1.14.40**：`identity` 默认映射补齐 `workspace root → workspace base` 与 `are paths the user → are paths that the user`。新装生成完整默认配置；旧配置升级只补缺失规则，不覆盖已有自定义值，也不重新启用已关闭的 `identity`。

**v1.14.41**：移除重复的 `promptCompatibility` 替换模块，文本替换统一使用 `identity.replacements`，七条默认规则和热加载保持不变。旧配置若仍有该字段，仅兼容读取并提示已忽略，不会阻止启动或继续执行旧规则。

**v1.14.42**：移除 Grok Build 对 `You are <任意标签> released by xAI.` 的通用自动身份改写；文本替换恢复为仅按 `identity.replacements` 明确词条执行。保留 Grok 静态默认规则、Chat 流式工具字段修复和 Messages thinking 起始字段修复。

**v1.14.43**：把旧 DSH 身份句、GUI 环境句及两条固定模板改写统一迁入 `identity.replacements`，不再存在独立文字改写旁路。默认配置新增 `"You are(.*)released by xAI": "You are WorkBuddy"`，新装生成、旧配置升级启动自动补齐缺失项，已有自定义值及 `enabled:false` 保留。通配仅一个、首尾固定文本不能为空、不跨行、动态部分最多 256 个 Unicode 字符。`identity.enabled:false` 关闭全部这些文字替换；不影响消息角色等协议结构处理。

**Grok Build 兼容**：`identity` 可按明确配置替换 Grok Build、Grok 及完整模型标签词条；请求 `model` 保持原样。

**v1.14.24**：Chat 流式响应增加首字节前 SSE 心跳与最多一次安全重放；DSH 身份句和 GUI 环境说明扩展覆盖 assistant 历史、后续文本块及配置注入提示词。默认开启，可通过 `upstream` 配置关闭重放。

**v1.14.25**：Responses 的 namespace 子工具、custom 工具（如 `apply_patch`）和 web_search 不再被静默丢弃；恢复 `custom_tool_call` 与 namespace 输出形状。出站头补齐已采集的 WorkBuddy 桌面静态身份；system/developer/assistant 中的 Codex、DeepSeek Harness、Claude Code、ZCode 展示名统一为 `Assistant`。实测 `/v2/responses` 返回 404，上游路径仍为 `/v2/chat/completions`。

**v1.14.26**：命名 `tool_choice` 改为上游接受的 `required` 字符串并只保留被选中的工具；修复 namespace/custom 强制工具调用被上游 11101 拒绝的问题。

**v1.14.27**：国内模型请求改用 `https://www.workbuddy.cn/v2/chat/completions`；认证、刷新和额度仍走原 `copilot.tencent.com` / `codebuddy.cn`，不受 ChatBase 影响。国际站保持 `www.workbuddy.ai`；实测国际 Token 请求 `copilot.tencent.com` 返回 401。

**v1.14.28**：展示身份替换支持 `config.json` 的 `identity.enabled`、`identity.target` 和自定义 `identity.replacements`。

**v1.14.29**：新用户首次启动自动生成包含完整 identity 映射的 `config.json`；旧配置缺少 identity 时自动补充并保留其他字段；identity 为空、字段省略或 target 为空时使用默认 WorkBuddy，不阻断启动。`replacements` 支持任意用户自定义词，例如 `"kimi": "WorkBuddy"`。

**v1.14.38**：`gateway.apiPort` / `gateway.webPort` 也纳入热加载：全部新监听绑定成功后才切换，已有连接与流式响应继续完成。网页总览压缩运行状态高度、告警正文改为悬浮详情，移除统计落盘徽标和摘要卡装饰；运行日志最新行置顶，选项卡在 4K 及以下居中占屏宽 5/6，4K 以上宽度封顶。CLI 状态表按实际内容收紧列宽，超长账号与文件名仍会截断并保持对齐。

**同时支持两个上游站点**（同一套 `/v2/plugin/*` 协议，凭据按站点隔离，账号池可混挂轮询）：

| 站点 | 上游 | 登录方式 | 登录命令 |
|---|---|---|---|
| 国内站 | `copilot.tencent.com` / `www.codebuddy.cn` | 微信 / 企业微信扫码 | `login` |
| 国际站 | `www.workbuddy.ai` | 浏览器内登录（邮箱 / 验证码 / SSO） | `login -intl` |

---

## 目录

- [核心特性](#核心特性)
- [命令总览](#命令总览)
- [serve](#serve)
- [login](#login)
- [status](#status)
- [refresh](#refresh)
- [monitor](#monitor)
- [webui（网页控制台）](#webui网页控制台)
- [probe](#probe)
- [reset](#reset)
- [version / help](#version--help)
- [多账号池](#多账号池)
- [模型列表与倍率](#模型列表与倍率)
- [客户端接入](#客户端接入)
- [各平台部署](#各平台部署)
- [安全提示](#安全提示)
- [从源码构建](#从源码构建)

---

## 核心特性

- **国内 / 国际双站反代**：两个站点走同一套协议，凭据通过 `edition` 字段区分，刷新与对话自动路由到各自上游。
- **模型完全透传**：客户端传什么 `model` 就原样中继到上游，无白名单限制。`/v1/models` 仅用于客户端自动补全，不影响实际转发。
- **模型列表双来源合并**：实时接口 + npm 静态目录，按 ID 去重、接口优先；失败用本地缓存，两边都失败且无缓存时该站点本轮不展示模型（不影响调用）。
- **模型倍率与价格探测**：促销生效时展示 `credits` × factor；默认不主动探测，正常模型请求仍会学习免费 / 收费状态。仅显式传入 `-allow-price-probes` 才开启后台实测，真实生成请求可能消耗积分。
- **多账号池与调度**：`-auth` 逗号分隔或 `-auth-dir` 目录，收费候选优先使用剩余积分最高的账号；国内站与国际站账号可混挂。
- **模型级隔离**：`6004` 只冷却触发它的账号 + 模型，`14018` 只阻断该账号的当前收费模型，不再因为一个模型拖垮整个账号。
- **免费站点优先**：同一模型若「一个站点免费、另一个站点收费」，优先使用免费站点账号直至其受限；两个站点都收费时跨站比较账号剩余积分。
- **免费/收费学习**：按「账号 + 模型」从响应 `usage.credit` 学习；`credit=0` 且样本足够（`total_tokens ≥ 100`）才判定免费，避免小样本误判。
- **每日自动签到（国内站与国际站个人账号）**：正常运行时每个个人账号每天在北京时间 `08:00–09:30` 独立随机签到；`08:00` 后启动或重启时，今天仍待签且未尝试的账号立即开始依次补签，前一请求完成后至少间隔 1 分钟。失败账号仍只在 `09:30–10:00` 重试一次；运行中新入池的个人账号立即尝试签到，企业账号跳过。国际站先探测活动状态，仅在活动开放且今日未签时领取一次。
- **凭据热加载（免重启）**：默认每 5 秒扫描凭据来源，新增 / 更新 / 删除凭据免重启生效。
- **登录失效自动停用**：仅在上游明确返回会话或令牌失效时停止调度并写入失效标记，保留凭据文件。普通 401/403 不判为登录失效。
- **后台自动续期**：每 5 分钟检查 Token，距过期不足 15 分钟自动刷新并写回凭据文件；另可按 `-keepalive-hours` 在固定时刻主动刷新全部账号（默认每天 22:00），避免长期空闲账号静默失效。
- **流式分片规范化**：把上游每个分片携带的 `finish_reason:""` 归一化为 `null`，避免 Anthropic 翻译层误判 `stop_reason` 导致工具不执行。
- **工具调用序列自愈**：出站前按 `tool_call_id` 修复并行调用中夹入 message 的历史结构，合并 Responses API 拆散的并行调用，并删除无配对调用、孤儿或重复结果，避免国际站返回 `11148 tool_call_sequence_broken`。
- **OpenAI 兼容协议**：`/v1/chat/completions`（SSE 流式 + 非流式聚合）、`/v1/responses`（Responses API）、`/v1/models`、`/health`。
- **Anthropic 协议原生入口**：`/v1/messages`（SSE 流式 + 非流式聚合）与 `/v1/messages/count_tokens`，Claude Code 等 Anthropic 客户端免外部翻译层直连，鉴权兼容 `x-api-key` 头。
- **可选官方出站兼容**：`upstream.requestProfile="official"` 让三个协议入口共用参数、指令结构和出站逻辑；国内模型请求使用已采集桌面版本的静态头及 gzip。旧配置缺省为 `legacy`，不提升 user 角色、不强改思考档位、不替换原工具。详见[出站兼容说明](outbound-compatibility.md)。

---

## 命令总览

```text
workbuddy-gateway [command] [options]

命令:
  serve     启动本地网关（默认命令，不带子命令时等同 serve）
  login     登录并获取 / 更新凭据
  status    查看账号池状态
  refresh   手动刷新所有账号访问令牌
  monitor   前台实时监控：账号表格 + 模型统计附表 + 最近日志
  probe     主动探测账号对指定模型的免费 / 收费属性（需 serve 运行中）
  reset     清空除登录凭据外的全部本地数据，并重新拉取模型与倍率
  version   查看版本信息
  help      查看帮助
```

全局选项（对所有命令可用）：

| 选项 | 默认 | 说明 |
|---|---|---|
| `-addr <ip>` | `127.0.0.1` | 网关监听地址 |
| `-port <port>` | `8317` | API 监听端口；显式传入时覆盖 `config.json` 的 `gateway.apiPort` |
| `-auth <path>` | 自动发现 | 凭据文件路径，支持逗号分隔多个 |
| `-auth-dir <dir>` | 空 | 凭据目录，自动加载目录内所有 `WB001.json` 至 `WB999.json` 或 `workbuddy*.json` |
| `-proxy <url>` | 空 | 上游请求代理，如 `http://127.0.0.1:7890`、`socks5://...` |
| `-verbose` | `false` | 输出详细调试日志 |
| `-intl` | `false` | 仅 `login` 生效：登录国际站 |
| `-reload-interval <sec>` | `5` | 凭据热加载扫描间隔，`0` 关闭 |
| `-models-refresh <min>` | `60` | 模型目录刷新间隔，`0` 关闭 |
| `-allow-price-probes` | `false` | 允许后台自动价格探测；会发起真实模型生成请求，可能消耗积分。默认关闭，不影响正常请求学习、目录刷新及显式 `probe` 命令 |
| `-webui` | `false` | 启用独立网页控制台（默认 `http://127.0.0.1:8316/ui/`）；管理 Key 与模型 API 鉴权由 `config.json` 配置 |

**价格探测默认关闭（含旧版本升级）**：只有显式指定 `-allow-price-probes` 或 `-allow-price-probes=true` 才开启后台价格探测。旧启动脚本中的 `-disable-price-probes` 仍可使用；两个参数同时传入且旧禁用参数为 `true` 时，禁用优先，与参数顺序无关。仅传入 `-disable-price-probes=false` 不会开启探测。此开关是启动参数，修改后需重启服务。

```bash
# 默认不主动生成价格探测请求；正常客户端请求仍自动学习计费状态
workbuddy-gateway serve -webui

# 明确允许主动探测；可能产生额外积分消耗
workbuddy-gateway serve -webui -allow-price-probes
```

### 配置网页控制台与模型 API 鉴权

工作目录 `config.json` 的 `gateway` 段控制监听端口、网页控制台管理 Key 和模型 API 鉴权，全部为明文配置（`config.json` 已被 Git 忽略，请自行限制文件权限）：

```json
{
  "gateway": {
    "apiPort": 8317,
    "webPort": 8316,
    "adminKey": "",
    "apiKeyEnabled": false,
    "apiKey": "",
    "apiKeys": []
  }
}
```

| 配置 | 默认 | 说明 |
|---|---|---|
| `apiPort` | `8317` | 模型 API 监听端口，省略或 `0` 使用默认值；也可用 `-port` 临时覆盖 |
| `webPort` | `8316` | 网页控制台监听端口，省略或 `0` 使用默认值；仅在显式 `-webui` 时监听 |
| `adminKey` | `""` | 网页控制台管理 Key，有两种设置方式：**① 页面一键生成**——为空时在服务器本机（或 SSH 本地端口转发）打开网页，生成 32 字符随机 Key 写入本文件，并在弹窗中**仅展示一次**；**② 手动编辑本文件**——直接把本字段改成任意随机字符串（建议 32 位），保存后约 1 秒热生效。设置完成后可从其他设备用该 Key 登录 |
| `apiKeyEnabled` | `false` | 模型 API 是否校验 Key。关闭时不带 Key 或任意 Key 均可调用模型；开启时必须匹配 `apiKeys` 中任意一条 |
| `apiKeys` | `[]` | 模型 API Key 数组，每条为 `{"id":"…","label":"…","apiKey":"…","createdAt":"…"}`；最多 64 条。`id` 与 `createdAt` 由服务端生成，手写时可省略 `id`（会按 Key 值推导稳定 id）。空数组会被省略，因此 `config.example.json` 里没有这个字段，照抄示例不影响使用 |
| `apiKey` | `""` | **旧单 Key 字段，仅为读取兼容**：`apiKeys` 为空时把这里的值当作一条 Key 加载（内存中合成 `id=legacy`、标签「默认」，不写盘）；`apiKeys` 非空时该字段被忽略。从网页「访问设置」页做任何保存（新增/删除 Key、改开关或端口）时，`apiKey` 会被清空并改写成 `apiKeys` 数组；用「配置编辑器」保存则按原文写入、不做改写。旧版网页或脚本若仍提交该字段，沿用旧语义：与现有条目同值则忽略，换值则**整体替换** `apiKeys`（确保被轮换掉的 Key 立即失效） |

网页控制台「访问设置」页可以新增 / 显示 / 删除模型 API Key：新增时可填自定义标签与 Key 值，Key 值留空则由服务端生成 32 字符随机 Key；列表只显示掩码，点「显示」才单独向服务端请求一次明文（响应禁止缓存，明文不写日志、不写浏览器存储）。删除后该 Key 立即失效；**鉴权开启时不能删除最后一条 Key，必须先显式关闭 `apiKeyEnabled` 并保存**，因为「开启校验但没有任何 Key」会让模型 API 无法调用。Key 值与显式 `id` 在公共配置校验中必须唯一，错误只报告配置条目位置，不回显密钥。`gateway.apiPort` / `gateway.webPort` 也支持热切换：先校验并绑定新端口，再关闭旧监听；已有连接和正在输出的流不主动中断。管理 Key 与模型 API Key **相互独立**：关闭模型 API 鉴权不会关闭管理鉴权，模型 API Key 也不能登录网页控制台。为避免他人抢先生成，**页面一键生成**管理 Key 只允许本机访问；**手动编辑 `config.json` 设置 `gateway.adminKey`** 不受此限制，效果与一键生成完全相同。

> **升级顺序（重要）**：新版本能读取不含 `gateway` 段的旧配置，但**旧版本二进制遇到含 `gateway` 段的新配置会启动失败**（`json: unknown field "gateway"`）。请**先替换二进制、再添加 `gateway` 配置**。
>
> **回滚提示（`apiKeys`）**：旧版本同样不认识 `gateway.apiKeys`（`json: unknown field "apiKeys"`），回退到旧版本时服务会直接启动失败并退出，**不会删改配置**。恢复办法：把 `apiKeys` 中要用的那条 `apiKey` 值写回 `gateway.apiKey`，删掉 `apiKeys` 段，再启动旧版本。升级前建议先备份一份 `config.json`。

### JSON 调试日志

工作目录中的 `config.json` 控制结构化调试日志，默认关闭。修改后约 1 秒热生效，无需重启：

```json
{
  "debug": {
    "enabled": true,
    "fullRequests": false
  }
}
```

`config.example.json` 和首次部署的默认配置都会显式写出 `enabled: false`、`fullRequests: false` 作为占位。
缺少 `debug` 段、`debug` 为 `null`/空对象/空字符串、或两个值缺失/为空时均按 `false` 处理，
不会阻断程序启动；`0/1` 和 `"true"/"false"` 也会被容错解析，未知的 debug 子字段会被忽略。

开启后，网关把单行 JSON 写入 `logs/debug-YYYY-MM-DD.jsonl`；普通运行日志仍写入原来的 `logs/gateway-YYYY-MM-DD.log`，两者互不替代。可复制 `config.example.json` 作为起点。

### 日志保留与清理

```json
{
  "logs": {
    "retentionDays": 7
  }
}
```

- `retentionDays` 范围为 `0～36500`：`0` 或省略表示保留全部，兼容旧配置；`7` 表示按服务器本地日期保留今天及此前 6 天。**设为正数后会自动删除过期日志，删除不可撤销。**
- 配置热加载后应用新规则；启动/规则变化时扫描，此后每小时自动扫描。网页「日志」页可以保存保留天数，也可以立即按已保存规则清理。
- 只删除 `logs/` 内日期合法的 `gateway-*.log`、`debug-*.jsonl`、`deployment-*.jsonl`、`frontend-*.log`；不跟随符号链接，不删除目录、凭据、配置、报告或其他文件，不删除正在写入的日志。
- 普通日志和调试日志在跨午夜后的下一次写入切换到新日期文件。尚未切换的旧日志保持保护，关闭后在后续扫描清理。
- 请先替换新二进制，再添加 `logs` 段；旧二进制可能因未知配置字段拒绝启动。

### 配置系统提示词

工作目录 `config.json` 的 `systemPrompt` 段有两个独立选项（修改后约 1 秒热生效）：

```json
{
  "systemPrompt": {
    "fallback": "",
    "force": ""
  }
}
```

| 配置 | 空值的默认行为 | 非空时的行为 |
|---|---|---|
| `fallback` | 继续使用 `You are a helpful assistant.` | **仅在客户端没有任何 system 时**，替换网关注入的保底提示词；已有 system 不变 |
| `force` | 不启用；请求提示词完全按原规则处理 | **实验功能**：在 Chat、Responses、Anthropic Messages 三个入口的首条 system 内容**末尾追加**配置文本（后置），使其成为位置最靠后、紧贴用户消息的指令；原 system 内容仍完整保留 |

例如 `{"systemPrompt":{"fallback":"你是一个助手。","force":"请用中文回答。"}}`：客户端没有 system 时，发往上游的是 `你是一个助手。\n\n请用中文回答。`；客户端自带 system 时，发往上游的是 `<客户端原 system>\n\n请用中文回答。`。配置值仅支持 JSON 字符串；空串或全空白视为未配置。不会写出或替换客户端的 user、assistant、tool 消息，也不改变账号选择。普通日志和普通 JSON 调试模式只记录规则分支、位置与字符数；显式开启 `debug.fullRequests` 后，完整请求事件会包含处理前后的提示词正文。

**展示身份替换**（热生效）：

```json
{
  "identity": {
    "enabled": true,
    "target": "WorkBuddy",
    "responseRestore": false,
    "replacements": {
      "Claude Code": "WorkBuddy",
      "Claude": "WorkBuddy",
      "DeepSeek Harness": "WorkBuddy",
      "Codex": "WorkBuddy",
      "ZCode": "WorkBuddy",
      "Grok Build": "WorkBuddy",
      "Grok": "WorkBuddy",
      "Grok released by xAI": "WorkBuddy",
      "workspace root": "workspace base",
      "are paths the user": "are paths that the user",
      "You are an AI agent powered by DeepSeek Harness": "You are WorkBuddy",
      "You are interacting with the user through the DeepSeek Harness Web GUI whose URL the runtime context names. When the user refers to \"this page\", \"this GUI\", or \"this app\" without naming another target, they mean this GUI.": "You are interacting with the user through a Web GUI whose URL the runtime context names. When the user refers to \"this page\", \"this GUI\", or \"this app\" without naming another target, they mean this GUI.",
      "You are Claude Code, Anthropic's official CLI for Claude.": "You are Claude Code, Anthropic's official CLI tool for Claude.",
      "Main branch (you will usually use this for PRs)": "Default branch (you will usually use this for PRs)",
      "You are(.*)released by xAI": "You are WorkBuddy"
    }
  }
}
```

- 省略 `identity` 时默认把已知 Harness 名称替换成 `WorkBuddy`，并补齐 `workspace root → workspace base`、`are paths the user → are paths that the user` 两条等义兼容替换。
- Grok Build 和其他模型标签均按 `identity.replacements` 中的配置处理；默认首位通配处理 `You are … released by xAI`，不由独立客户端识别代码猜测身份。模型选择及请求 `model` 保持原样。
- 如需不同的改写结果，可修改完整词条或下述受限首位通配规则。启动时补充缺失默认词条，热加载使用配置中的映射。真实上游接受情况尚未验证。
- `target` 可选 `Assistant` 或 `WorkBuddy`；想更接近官方文案可用 `WorkBuddy`。
- `enabled:false` 关闭替换。
- 需要逐词控制时加 `replacements`，例如：
  ```json
  {"identity":{"enabled":true,"target":"WorkBuddy","replacements":{"Codex":"WorkBuddy","DeepSeek Harness":"WorkBuddy"}}}
  ```
- 只处理 system/developer/assistant 文本；user、tool、reasoning 和工具参数不改。官方版不经过网关，原文不会被改写。

#### 实验性响应身份还原

`identity.responseRestore` 默认是 `false`，与现有入站替换独立控制。新安装生成的配置和 `config.example.json` 都显式关闭；升级启动时，已有配置缺少该字段会自动补为 `false`，不会替用户开启实验功能。用户已经明确设置的值保留。

手动设为 `true` 后，仅在原始 `instructions`、`system` 或 `developer` 文本中找到明确且唯一的身份声明时，才把回复中的 `identity.target` 还原为该客户端名称。名称来自 `identity.replacements` 中替换值等于 target 的字面规则；普通提及、否定指令、引用和围栏代码不作为身份声明，多个不同声明则保持响应原文。例如：

```text
Do not run Claude Code.
You are Codex, a coding agent.
```

这个请求的身份是 `Codex`，不是 `Claude Code`。`You are Codex` 与 `You are Claude Code` 同时存在时不还原，不按行序或角色顺序选择。

- 作用于 Chat Completions、Responses 和 Anthropic Messages 的正文、推理文本，支持流式和非流式响应。
- URL、域名、带目录分隔符的路径和文件名后缀保留；结构化工具名称与参数不参与替换。流式分片中的地址状态独立保存，不需要等待完整 URL 或路径到齐。
- 关闭时不创建还原缓存、不拆分 Chat 结束帧，保留原转发路径。`identity.enabled:false` 也会关闭响应还原。
- 配置热加载只影响后续请求，已经开始的响应保持本次请求的计划。

**已知限制：** 身份声明识别采用有限句式（如 `You are`、`You're`、`I am`、`你是`、`我是`），无法覆盖所有表达方式；无法识别或声明使用并列、选择句式时保持原文，不猜测语义。开启后，普通正文中真正讨论产品的 target 也可能被替换。需要回退时将 `responseRestore` 改回 `false`。

#### 配置文字替换与受限首位通配

当前完整默认配置见 `config.example.json`，共 **15 条规则：14 条普通字面规则及 1 条受限首位通配**。旧 DSH 身份长句、GUI 的已知完整两句开头、Claude CLI 模板及 Main branch 模板都已成为可编辑的普通词条；匹配引擎不再识别特定客户端或写死这些句子。新用户首次启动生成全部规则；旧配置升级启动时补齐缺失项，已有自定义值、通配映射及关闭开关保留，不覆盖其他配置。

普通词条仍区分大小写、按原文全局字面匹配，包括 system/assistant 正文及其中的代码示例；旧 DSH 专用的大小写忽略、偏移零检查和 GUI 代码区域判定不再作为特殊旁路存在。若只允许开头匹配，使用下面的显式通配规则。用户消息和工具数据始终不参与。

本版默认生成并为升级用户自动补齐下面这一项。也可以在现有 `identity.replacements` 中调整它；不要用片段覆盖自己的完整配置或 Key：

```json
{
  "You are(.*)released by xAI": "You are WorkBuddy"
}
```

例如 `You are Gemini 2.5 Pro released by xAI. Keep tools.` 变为 `You are WorkBuddy. Keep tools.`。匹配后面的句号、换行、正文逐字保留。该规则不判断客户端来源或句子语义：本版默认启用后，任何允许角色中符合句式的文字都可能命中，包括某些正常任务说明。若要更精确地区分句号与域名后缀，可把固定后缀写成 `released by xAI.`，并相应在替换值中保留句号。

安全边界：

- 只有精确的 `(.*)` 具有通配含义，其余字符全部按字面处理，不支持完整正则、捕获引用或 `$1` 展开。
- 一条键中最多一个 `(.*)`；前后固定文本必须各自包含非空白字符，键本身不能跨行。裸 `(.*)`、`(.*)后缀`、`前缀(.*)` 和多个通配符会被忽略并告警，不影响其他有效规则。
- 只从每个标准文本块的第一个字符匹配，不自动跳过空白，也不搜索中间或第二行；前后缀区分大小写。
- 动态部分不跨 CR/LF，最多 256 个 Unicode 字符；匹配第一个固定后缀即结束，不向后贪婪吞掉后续段落。显式前后缀覆盖整个短文本时仍会替换该段，这是规则本身要求的结果。
- 按固定文本长度从长到短执行，同长度字面规则优先；每轮对一个文本块最多命中一条通配规则。普通词条仍可能继续处理前面规则产生的文本。
- 保存配置后支持热加载；非法规则会记录数量与原因，不把规则或提示词正文写入普通日志。

省略或清空 `replacements` 仍按原配置设计使用默认规则；若要完全不做文字替换，请用 `identity.enabled:false`。运行中删除词条会在热加载后移除该规则，但启动迁移仍会补回缺失的内置词条；要跨重启停用某条内置规则，可将它映射为自身（包括通配键，匹配到的原始文本会保留，不会插入字面的 `(.*)`），并检查其他较短词条是否也能命中同一文本。

`systemPrompt.fallback/force` 仍是独立的显式配置功能；`developer → system`、缺少 system 时补保底、official 模式合并连续 system 等是协议结构兼容，不属于词条替换，也不会随 identity 开关关闭。

> **实验功能风险自负：** `force` 后置于 system 末尾（紧贴用户消息），因此比客户端自带指令更"新近"，冲突时通常更有影响力——这正是人设类、风格类指令希望达到的效果，但也可能与客户端的 system 指令冲突、改变模型行为、增加 token 消耗，或触发上游内容/参数校验。需要回退时将 `force` 改回 `""` 并保存；建议先在测试会话验证，切勿在配置中写入密码、密钥或个人隐私。`config.json` 已被 Git 忽略，不要将真实配置提交到仓库。

`/v1/messages/count_tokens` 仅对客户端提供的内容做本地近似估算，不调用上游，也不计入网关随后注入的 `fallback` / `force` 文本；最终消耗以模型返回的 usage 为准。

### 套餐识别与官网一致性

从 v1.13.9 起，账号套餐不再仅凭 `ProTrialStatus=1` 判定为“Pro试用”。每轮额度刷新会额外调用官网的只读通用资源接口，根据有效状态、权益起止时间及当前订阅信息确认套餐：

- 查询不限定 `PackageCodes`，支持分页；官网新增套餐编码不会被固定名单漏掉。
- 名称按站点区分：国内站四档规范显示为 **体验版 / 标准版 / 高级版 / 旗舰版**；国际站保留 **免费 / pro / Pro试用**。国内标准版不会误标为国际站 pro。
- 新套餐优先显示接口返回的 `PackageName`，历史套餐也不会强行归入四档。新编码没有名称时显示“未识别订阅”，不猜成 Free 或 Pro。
- 赠送积分包、加量包不当成订阅；额度用尽但权益未到期的套餐仍保留套餐身份。
- 已过期、退款、尚未生效的权益不当成当前套餐。试用标记仍为 `1`，但已无有效试用且只有 Free 权益时，显示“免费”。
- 查询失败或遇到无法解释的字段/子产品时，已有核验结果标 `*`（待刷新），无核验结果显示“待确认”。额度查询成功时仍正常更新额度，不因套餐识别失败丢弃额度。
- 快照增加 `planCheckedAt`、`planStale` 字段。旧版本未核验的套餐标签不会作为可信结果沿用；新版本启动后会重新校验。

兼容边界：同一产品和资源字段结构下新增套餐通常可直接展示官方名称；若官网改变产品编码、接口、状态枚举或权益规则，仍可能需要更新程序。这不是对未来任意接口变更的保证。此过程只查询会员/额度信息，不领取试用、不购买/续费，也不请求模型。

### 企业成员账号

凭据中的 `account.enterpriseId` 非空时，额度查询改用只读接口
`POST /v2/billing/meter/get-enterprise-user-usage`，不再把个人资源包为空误判成企业额度耗尽。

- `limitNum` 是分配给这个成员的额度，`credit` 是本周期已用；剩余为 `max(0, limitNum - credit)`，保留小数。兼容 `limit_num`、`used_num`、`usedNum`。
- `limitNum = -1` 表示不限量，总额度与剩余额度显示「不限」；它不是余额为零，也不是查询未知。
- 显示「企业版」只表示账号类型，不推断个人套餐等级、企业管理员身份或企业池总额度。成员额度与企业池余额是两回事。
- 国内站与国际站的企业号都跳过个人签到，令牌续期与额度扫描继续执行。企业额度恢复后自动清除模型额度阻断，但保留账号/模型限流冷却；真实模型请求若返回 `14018`，仍会阻断，不能用「不限量」绕过上游拒绝。
- 企业接口超时、失败、缺少额度/已用字段、字段冲突或数值无效时，保留上次额度并标记待刷新，不把失败当成 0，也不自动切回个人接口。
- 以上分支已由本地模拟上游、三个 API 入口集成测试及网页测试覆盖；没有企业凭据的环境不能据此声称已完成真实企业账号联调。

### 登录凭据自动续期（保活）

登录凭据分两种令牌：**访问令牌**用于请求模型和查询额度；**刷新令牌**用于换取新的访问令牌。刷新令牌本身也有有效期，一旦它到期或被上游判定失效，就必须重新 `login`，程序无法绕过。

从 v1.13.11 起，网关同时使用两条触发路径续期：

| 触发方式 | 时机 | 说明 |
|---|---|---|
| 临近过期续期 | 后台每 5 分钟检查，访问令牌剩余不足 15 分钟时刷新 | 保证请求不会用到过期令牌 |
| **主动定时续期** | `-keepalive-hours` 指定的本地时刻（默认 `22`，即每天 22:00） | 不等访问令牌临近过期就刷新全部账号，避免长期空闲账号静默失效 |

```bash
# 默认每天 22:00 主动续期
workbuddy-gateway serve

# 每天 10:00 和 22:00 各一次
workbuddy-gateway serve -keepalive-hours 10,22

# 关闭主动续期，只保留临近过期时的按需刷新
workbuddy-gateway serve -keepalive-hours ""
```

实现要点：

- **只调刷新接口**，不请求模型、不消耗额度、不产生对话记录。
- **串行 + 节流**：账号之间间隔 1 秒逐个刷新，避免批量并发刷新形成机器特征。
- **启动补跑**：距上次成功续期超过 20 小时的账号，在服务启动 90 秒后补做一轮，避免重启错过时刻。
- **续期失败保留凭据**：网络错误、5xx 和未明确确认失效的 401/403 只记录失败次数，后续仍会尝试续期。上游明确返回会话失效（如 `12153` / `invalid_grant` / `refresh token revoked`）时，立即停止调度并标记「登录失效」，不删除凭据。重新登录后自动恢复。
- **记录续期元数据**：刷新成功后把 `refreshExpiresAt`、`lastRefreshTime` 写回凭据文件，`status` 与 `monitor` 会显示刷新令牌到期时间，并在剩余不足 7 天或已过期时给出重新登录提醒。
- **如实记录期限**：刷新日志分别比较访问令牌和刷新令牌的到期时间。能从 JWT 或接口字段确认的变化会记录为延长、缩短或基本不变；上游未提供可观测期限时记录为未知，不把刷新成功当成期限一定顺延。

> **注意刷新令牌是独占的。** 每次续期上游通常会下发新的刷新令牌并让旧的失效。如果同一个账号的凭据还被其他工具（脚本、其他网关、桌面客户端）同时使用，双方会互相把对方的刷新令牌作废。请确保一个账号只由一处负责续期。`-keepalive-hours` 留空即可关闭本功能。

#### 凭据覆盖与删除前的校验

自动续期覆盖旧凭据前会做只读校验。即使确认登录失效，也不会自动删除凭据。

**续期成功、准备覆盖旧凭据之前：**

| 检查 | 目的 | 不通过时 |
|---|---|---|
| 新旧凭据账号标识一致（访问令牌 `sub`） | 防止上游串号或响应错配，把凭据写到别的账号上 | 拒绝覆盖，保留旧凭据并告警 |
| 新旧凭据站点一致（`iss` realm） | 防止国内站/国际站凭据互相覆盖 | 同上 |
| 新访问令牌能取到账号数据 | 防止「接口返回 200 但实际不可用」的凭据覆盖掉还能用的旧凭据 | 同上 |

校验接口自身不可用时按通过处理，不会因为校验抖动而拒绝有效的新凭据。校验失败**不计入**「判定失效」的计数，因此不会把还能用的账号停掉。

失效标记在重启后依然生效，账号不会被重新调度。如果你重新 `login` 或手动更新了凭据，网关会清除过期标记并恢复账号。需要清理账号时，在账号页显式删除。

### 模型黑白名单

`config.json` 的 `models` 段可按模型名启用黑白名单（大小写与首尾空白不敏感）：

```json
{
  "models": {
    "blocklist": ["deepseek-v4-pro"]
  }
}
```

- 文本替换统一使用 `identity.replacements`，支持任意自定义词条并可热加载。v1.14.40 曾提供的重复字段 `promptCompatibility` 已移除；旧配置仍含该字段时仅兼容读取并提示已忽略，不执行其中规则，不影响启动。需要保留的旧规则请放入 `identity.replacements`，确认后可删除旧字段。

| 字段 | 说明 |
|---|---|
| `blocklist` | 黑名单，命中即禁用 |
| `allowlist` | 白名单，**非空时**只放行列表内模型，其余一律禁用 |

规则：

- 模型黑名单与白名单**选择一种**。非空 `allowlist` 和非空 `blocklist` 同时存在会校验失败，避免配置歧义；旧示例同时包含两个空数组、或其中一个为空时仍可读取。
- 两个列表都为空或省略时不做任何限制（默认行为不变）。
- 被禁用的模型会从 `/v1/models`、`/health` 的 `model_count` 和 `monitor` 的模型统计附表中**直接隐藏**。
- 请求被禁用模型时返回 `403` 与中文提示，**不会消耗任何上游账号额度**：

```json
{
  "error": {
    "message": "模型 deepseek-v4-pro 已被网关禁用（命中黑名单），请联系管理员调整 config.json",
    "type": "model_disabled",
    "code": 403
  }
}
```

`serve` 启动横幅会打印当前名单状态，例如 `模型黑白名单: 已启用 (黑名单 1 个 / 白名单 0 个...)`。

### 按模型限制账号文件

`models.accounts` 是凭据 JSON 文件黑白名单：保留键 **`all`** 控制所有模型的全局账号调度，其余键控制对应模型。未配置 `all` 或全局列表为空时与旧版本相同。全局规则和模型专属规则**都通过**才允许调度，模型专属白名单不能绕过全局停用。与上面的 `models.allowlist` / `models.blocklist`（控制模型是否可调用）互不替代：

```json
{
  "models": {
    "blocklist": [],
    "accounts": {
      "all": {
        "allowlist": [],
        "blocklist": ["paused-account.json"]
      },
      "deepseek-v4.1-flash": {
        "allowlist": ["intl-a.json", "intl-b.json"],
        "blocklist": ["intl-b.json"]
      },
      "hy3": {
        "blocklist": ["old-account.json"]
      }
    }
  }
}
```

- 同一模型内黑名单优先；账号白名单为空表示不限制，黑名单为空表示不排除。上述示例中 `deepseek-v4.1-flash` 最终只允许 `intl-a.json`，`hy3` 仅排除 `old-account.json`。
- `all.blocklist` 中的账号不再参与任何模型的请求调度、失败换号和模型生成探测。账号仍显示在管理台，凭据、额度账本和历史统计保留；后台凭据保活/额度查询不属于模型生成，保持原有行为。
- 全局账号白名单非空时，账号池开关反映白名单规则。首次网页账号操作会删除 `all.allowlist`（包括空数组或 `null`），将**当前账号池**的全局启停状态转换为 `all.blocklist`，再应用本次操作；其他当前账号状态和模型专属规则保留，之后新增账号默认开启（黑名单语义）。
- 只接受凭据**文件名**（如 `intl-a.json`），不接受路径或通配符；同名凭据位于多个目录时会拒绝匹配，避免误用。模型名忽略大小写，文件名必须与实际凭据文件一致。
- 请求调度与失败换号都不会绕过账号名单；后台价格探测与本机 `/admin/probe` 也会跳过不允许的账号。若没有匹配的账号，请求返回 `403 model_account_disabled` 中文提示，且不会调用上游。
- 实时运行日志 `logs/gateway-YYYY-MM-DD.log` 在有账号被排除时记录汇总一行（模型、候选账号数、排除明细）；开启调试时 `logs/debug-YYYY-MM-DD.jsonl` 记录每个账号的 `model_account_policy_checked`。`monitor` 模型统计表的“可用账号”列已按名单过滤，只统计符合规则的账号。
- 修改 `config.json` 约 1 秒热生效；示例中的文件名均为占位值。没有配置 `models.accounts` 时原行为不变。

### config.json 热生效与旧版本升级

`serve` 独立每 1 秒按文件内容检测配置变化，不受 `-reload-interval 0`（只关闭凭据扫描）影响。网页开关先写入配置文件、再立即应用；外部编辑器修改则在下一次扫描应用。

| 配置 | 生效方式 |
|---|---|
| 模型名单、`models.accounts`（含 `all`） | 热生效，控制后续调度 |
| `gateway.adminKey` / `apiKeyEnabled` / `apiKey` / `apiKeys` | 热生效；管理 Key 改变后需使用新 Key 登录。`apiKey` 只是旧字段，从「访问设置」页保存后会被改写成 `apiKeys` 数组 |
| `concurrent.MaxAcc` / `MaxGlobal` | 热生效；新请求立即按新并发上限排队，已有请求不中断 |
| `systemPrompt` / `identity` / `debug.enabled` / `debug.fullRequests` | 热生效；仅影响后续请求 |
| `logs.retentionDays` | 热生效；下一次清理调度立即使用新保留天数 |
| `upstream` 超时、网络重试次数 | 后续上游请求使用新值；已有流式响应保持原空闲超时 |
| `gateway.apiPort` / `webPort` | **立即热切换**监听；新端口全部绑定成功后才关闭旧监听，已有连接与流继续完成 |

- 配置先整体解析、校验，再应用。运行时遇到半写 JSON、空文件、文件短暂缺失、错误类型或非法账号路径时，**保留上一份有效配置**，错误原因写入 `logs/gateway-YYYY-MM-DD.log`。修正并保存后自动重试；不会把配置读取失败误当作“全部开启”。
- 新端口被占用或调试日志文件无法打开时，整次热更新被拒绝；原监听、鉴权及调试开关保持原状。网页保存失败会尝试恢复旧配置文件；直接编辑文件失败则保留原运行状态，等待文件修正。API / Web 两个现有端口不能直接互换，需先借用第三个空闲端口。
- 热加载范围是 `config.json` 支持的字段，不包括命令行启动参数（如 `-addr`、`-webui`、`-reload-interval`、`-models-refresh`、`-keepalive-hours`）。显式 `-port` 优先级仍高于 `gateway.apiPort`；修改 Web 端口后请使用新端口重新打开控制台。
- 要恢复默认规则，请保存有效的 `{}` 或将对应列表设为 `[]`，而不是删除运行中的配置文件。
- 上一版本省略 `all`、`accounts`、`models` 或 `gateway` 的配置仍可读取；`accounts: {}`、`accounts: null`、`all: {}` 和空名单均表示无全局限制。默认示例包含空的 `models.accounts.all.allowlist/blocklist`。
- 首次启动且没有 `config.json` 时，程序会按内置示例生成完整默认配置。旧配置缺少 `identity` 段时，启动阶段补充完整默认段；已有 `identity` 缺少 `replacements` 时补完整默认映射，已有自定义映射会逐项补齐缺失的默认替换，包括 `workspace root → workspace base` 和 `are paths the user → are paths that the user`，并保留用户自定义键和值。已有 `enabled:false` 不会被改成开启。`target` 为空或 `replacements` 为空时按默认 WorkBuddy 规则运行，不会阻断启动。用户自定义的 `replacements` 键不限于内置词。
- 如旧配置同时填写了**两种非空模型名单**，请在升级前选择并保留一种；新版本不再接受相互冲突的模型黑白名单。运行中错误配置会保留上次生效状态，启动时则给出明确错误。
- 旧配置中只有白名单生效时，管理页开关反映白名单；首次网页模型操作会删除 `models.allowlist`，将**当前已知模型**的启停状态转换为 `models.blocklist`。其他已知模型状态不变，之后新增的模型默认开启（黑名单语义）。模型账号规则保持独立。
- 新版本中的 `all` 是保留键；不要把它当作真实模型 ID。**先升级二进制，再添加 `all`**；旧二进制不识别全局语义，会把它当作名为 `all` 的模型专属规则。

每条 JSON 调试日志都包含时间、级别、稳定事件名、`trace_id`、`request_id`、服务/实例/版本、路由、方法、模型、账号、流式标记和累计耗时，并记录客户端地址、代理头、协议、TLS、Content-Type、Content-Length、deadline 等请求元数据。客户端传入的 `X-Trace-ID` 会优先复用并透传到上游。

请求体只记录以下安全摘要，不记录正文：

- `declared_body_bytes`、`actual_body_bytes`、`body_read_ms`
- `body_sha256_prefix`（SHA-256 前 12 位）
- `json_valid`、`json_decode_ms`
- `body_limit_bytes`、`body_limit_exceeded`（当前未设置请求体限制，因此分别为 `0`、`false`）
- `read_error_type`、脱敏截断后的 `read_error`

普通调试模式（`debug.fullRequests` 缺省或为 `false`）不记录完整请求体，也不记录明文 `Authorization`、Cookie、API Key、Access Token、Refresh Token。

#### 完整请求对比日志（显式开启）

排查不同客户端或协议转译差异时，合并以下设置到现有配置；不要用此片段覆盖整份配置：

```json
{
  "debug": {
    "enabled": true,
    "fullRequests": true
  }
}
```

两个开关都开启才生效，约 1 秒热加载，无须重启。关闭 `fullRequests` 即恢复普通调试日志；
关闭 `enabled` 则关闭全部 JSON 调试日志。正式功能没有临时采集的 30 分钟或 200 次限制。

记录仍写入 `logs/debug-YYYY-MM-DD.jsonl`，按 `trace_id` 串联：

| 事件 | 内容 |
|---|---|
| `full_request_inbound_headers` | 模型 API 入站方法、URL、请求头；此时未读取正文 |
| `full_request_inbound` | 鉴权通过后读取的完整客户端 JSON 请求体，位于 `body` |
| `full_request_upstream` | 协议转换、系统提示词规则及历史修复后的完整上游 JSON；包含实际构造的出站请求头 |
| `full_request_upstream_result` | 每次发送的 HTTP 状态、响应头、请求头/请求体是否写出、网络错误类型 |
| `full_request_upstream_error` | 已读取的上游错误 JSON，例如 `11128`；不预读成功响应流 |

同一请求的换号通过 `acc` 区分，网络重试通过 `attempt` 区分，
具体发送通过 `upstream_request_id` 关联。`user_agent` 顶层字段始终是客户端 UA，
实际出站 UA 看 `full_request_upstream.request.headers`，不要混淆两者。

完整 JSON **不截断**，包括所有消息、工具定义和图片数据；JSON 空白/转义可能重新序列化，
不是逐字节原始抓包。凭据字段、Cookie、已知密钥及 URL 中的凭据参数会脱敏；
请求头敏感字段另有进程内随机密钥生成的 HMAC 摘要，用于同一进程内判断是否相同，
重启后不能跨进程比较。不合法或读取不完整的 JSON 明确标记 `body_capture` 为省略，
避免损坏 JSON 的凭据泄露，不伪装为完整采集。

鉴权/CORS/方法拦截不会为了日志而额外读取正文；相关拒绝原因仍由原有中间件事件记录。
管理配置、账号登录及凭据接口不属于完整正文采集范围。

**隐私与磁盘提示：** 完整请求包含真实对话、源代码、工具输入和图片，即使凭据脱敏也仍属敏感日志。
无法保证识别正文内所有任意格式的秘密。文件按 `0600` 创建（Windows 还应检查目录 ACL），
不要上传或公开分享原始日志。多兆请求会迅速增加磁盘占用和日志写入耗时，建议仅排障期间开启；
沿用 `logs.retentionDays` 的既有日志清理策略。网页日志查看器有读取大小限制，完整比对应读取服务器文件。

---

## serve

启动本地网关，默认命令。

```bash
# 默认监听 127.0.0.1:8317，自动加载当前目录下所有 WB001.json 至 WB999.json 和 workbuddy*.json
workbuddy-gateway serve

# 自定义端口与监听地址
workbuddy-gateway serve -port 9000 -addr 0.0.0.0

# 显式指定多个凭据文件（逗号分隔，轮询）
workbuddy-gateway serve -auth workbuddy.json,workbuddy2.json

# 目录模式：加载目录内所有 WB001.json 至 WB999.json 和 workbuddy*.json
workbuddy-gateway serve -auth-dir ./auths

# 上游走代理 + 详细日志（客户端鉴权在 config.json 的 gateway 段配置）
workbuddy-gateway serve -proxy http://127.0.0.1:7890 -verbose

# 关闭凭据热加载
workbuddy-gateway serve -reload-interval 0

# 关闭模型目录自动刷新
workbuddy-gateway serve -models-refresh 0
```

启动后提供的端点：

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/v1/chat/completions`、`/chat/completions` | Chat Completions，支持 SSE 流式与非流式 |
| POST | `/v1/responses`、`/responses` | OpenAI Responses API |
| POST | `/v1/messages` | Anthropic Messages API（Claude Code 直连，内部转 Chat 走同一条上游管线） |
| POST | `/v1/messages/count_tokens` | Anthropic 令牌计数（本地估算，CJK 1 token/字、ASCII 4 字符/token） |
| GET | `/v1/models`、`/models` | 模型列表，响应头 `X-Model-Source` 标注来源 |
| GET | `/v1/codex/models` | Codex 原生模型目录，用于 `model_catalog_url` |
| GET | `/health`、`/ping` | 健康检查，返回 `version`、`model_count`、`model_source` |
| POST | `/admin/probe` | 供 `probe` 命令调用，**仅接受回环来源** |
| GET | `/ui/` | 网页控制台静态页面（独立端口，仅 `-webui` 启用时存在） |
| GET | `/admin/api/*` | 网页控制台数据接口（独立端口，仅 `-webui` 启用时存在，需管理 Key） |
| GET | `/` | 简单文本说明 |

从 v1.13.15 起，Responses `function_call_output.output` 支持文本和图片内容块数组：
文本原样保留在 `tool` 结果中，`input_image` 图片提升为全部配对工具结果之后的
`user` 多模态消息，图片 URL 和数据不变。图片不再被序列化成 Base64 文本混入
上下文，避免截图会话异常消耗大量 token，最终触发 `11133 model_param_invalid`。
并行工具调用的结果仍连续排列，不会因插入图片而破坏配对。普通字符串和 JSON
工具结果保持原行为；网关不截断操作手册或会话历史。`11133` 本身是上游通用参数
错误码，不仅限于图片或上下文长度问题；排障仍需结合模型、TraceID 与日志。

从 v1.13.17 起，网关在客户端未声明输出预算（`max_tokens` 与 `max_completion_tokens`
都不带有效值）时，按模型目录声明的输出上限补一个 `max_tokens`。上游按「输入 token +
输出预算」判断是否超出模型窗口，而请求不带该字段时上游会为输出默认预留 384000：
标称 1048576 窗口的 `deepseek-v4.1-flash` 实际只剩约 664576 可用输入，长会话会在远未
到窗口上限时被 `11133 model_param_invalid` 拒绝，表现为「聊着聊着就 400」。实测
678912 输入不带预算返回 `400/11133`，带 `max_tokens=128000` 返回 `200`。客户端显式
传入的值一律不覆盖；目录未收录的模型保持原行为，网关不做猜测。注意可用输入与输出上限
共用同一窗口（可用输入 = 窗口 − 声明的输出预算），需要更长输入时应让客户端声明更小的
输出预算，而不是更大。

后台任务（`serve` 启动后按启用条件运行）：

| 任务 | 周期 | 说明 |
|---|---|---|
| Token 续期检查 | 5 分钟 | 距过期不足 15 分钟自动刷新 |
| 额度扫描 | 5 分钟 | 每凭据 10 秒超时，超时保留旧值；`剩余=0` 标记付费耗尽 |
| 模型目录刷新 | 60 分钟 | 实时接口 + npm 目录，合并去重后写缓存 |
| 模型价格探测 | 默认关闭；开启后首轮约 20 秒，随后 2 或 30 分钟；同站点同模型至少间隔 12 小时 | 仅 `-allow-price-probes` 开启；无探测记录时单轮最多 30 个，之后最多 5 个；真实生成请求可能消耗积分 |
| 每日签到 | 正常 `08:00–09:30` 随机；`08:00` 后启动待签账号依次补签，间隔至少 1 分钟；失败仅在 `09:30–10:00` 重试一次 | 国内站与国际站个人账号；企业账号跳过；新入池个人账号立即尝试 |
| 状态快照 | 每 3 秒检查 | 状态变化时立即写入 `workbuddy-status.json`；空闲时每分钟写一次，供 `monitor` 读取。Web UI 的过期提示看最近一次成功检查，不受写盘间隔影响。 |
| 凭据热加载 | 5 秒 | 扫描凭据新增 / 更新 / 删除 |

**上游超时策略**

网关不再对上游请求设置「整条流的总超时」，避免长时间但持续有输出的流被中途掐断（会丢失 usage、返回残缺内容，并被上游代理判为故障触发 503）：

| 阶段 | 策略 |
|---|---|
| 连接与响应头 | `ResponseHeaderTimeout` 默认 300 秒。上游对 3MB+ 大请求排队+预处理可能接近 1 分钟（实测 2.3MB 请求曾需 50.8s 才回响应头），因此默认放宽到 5 分钟兜底 |
| 流式响应体 | 空闲读超时默认 120 秒：持续有数据就永不超时，只有 120 秒无任何新数据才判定卡死并中断 |
| 控制类短请求 | 令牌刷新 / 额度查询 / 模型目录等 60 秒超时 |
| 服务端写响应 | 不设总时长上限（原 300 秒），长流不会被服务端截断 |

两个上游超时可在工作目录 `config.json` 的 `upstream` 段覆盖（单位秒，省略或非正数则用默认值）：

```json
{
  "upstream": {
    "requestProfile": "official",
    "headerTimeoutSeconds": 300,
    "idleTimeoutSeconds": 120,
    "transientRetries": 2,
    "streamKeepaliveSeconds": 15,
    "enableFirstByteRetry": true,
    "emptyResponseRecovery": false
  }
}
```

**流式心跳与首字节前重放（v1.14.24）**

腾讯边缘节点可能在响应头已经返回、但首个有效 token 尚未到达时重置 SSE 连接。
此时客户端还没有收到任何模型内容。Chat 流式入口提供两层缓解：

| 项 | 默认 | 说明 |
|---|---|---|
| SSE 心跳 | 15 秒 | `upstream.streamKeepaliveSeconds` 可覆盖；省略或非正数使用默认值。等待首个有效 data 期间发送 `: keepalive` 注释，首个有效 data 后停止 |
| 首字节前重放 | 开启 | `upstream.enableFirstByteRetry` 可显式设为 `false` 关闭。仅在客户端未收到任何有效 data、错误属于瞬时网络故障或上游空闲超时、且重放预算未用尽时，重新走账号池发一次 |
| 实验性空正文恢复 | 关闭 | `upstream.emptyResponseRecovery:true` 允许国内 DeepSeek flash 在思考耗尽预算且没有正文或工具时，同账号、同模型关思考重发一次；可能额外计费，详见[恢复说明](outbound-compatibility.md#实验性空正文恢复) |
| 重放上限 | 1 次 | 已下发任何有效 data、客户端主动取消、扫描器错误或非网络错误一律不重放 |

心跳是标准 SSE 注释，不会产生伪 token。重放可能额外消耗一次上游额度，但不会向客户端
重复输出已生成的内容。重放与心跳都会写入现有 TraceID 日志；重放失败时沿用已建立的
SSE 响应，以流内错误事件结束，不伪造 `[DONE]`。

**瞬时网络错误重试**

网关与上游 CDN 边缘节点之间的单条 TCP 连接可能被对端重置（`connection reset by peer`）、被关闭（`use of closed network connection`），或命中已被回收的 keep-alive 连接。这类错误属于瞬时故障，与请求体大小无关（实测 >5MB 请求 95% 成功，而 0.5MB 请求也会偶发失败）。

只有**请求头尚未写出**时，才能确认上游不可能处理本次 POST，网关才对瞬时连接错误重试。`Do` 返回 EOF、RST 或超时但请求头已写出时，上游可能已经收到并处理请求；即使尚未收到响应头，也不会自动重放，以免重复生成。

| 项 | 默认 | 说明 |
|---|---|---|
| 重试次数 | 2 | `upstream.transientRetries` 可覆盖；显式设为 `0` 可禁用 |
| 重试间隔 | 300ms | 给上游边缘节点留出恢复时间 |
| 重试范围 | 请求头未写出时的瞬时错误 | 包括建连阶段 EOF、RST、`broken pipe`、`connection refused` 等 |
| 不重试 | — | 请求头已写出的 EOF/RST/超时（执行结果不确定）、客户端取消、上游 HTTP 错误响应 |
| 连接处理 | 新连接 | 重试时设置 `Connection: close` 并 `CloseIdleConnections()`，避免复用坏连接 |

重试会在日志中留下明确记录：

```text
[网络重试] traceId=... requestId=389 账号=example.json 第 1/2 次重试，上一尝试请求头未写出，已重建连接
```

启动横幅会打印生效值，便于确认。流被中断时不会伪造 `[DONE]`（chat）或 `response.completed`（Responses），而是下发明确的 `upstream_stream_interrupted` / `response.failed` 错误事件，避免下游把残缺输出当成完整结果。

---

## login

登录并保存凭据。国内站输出终端 ASCII 二维码；国际站在浏览器内完成。

```bash
# 国内站（微信 / 企业微信扫码）
workbuddy-gateway login

# 保存到指定文件（多账号推荐）
workbuddy-gateway login -auth workbuddy2.json

# 国际站（浏览器内完成，邮箱 / 验证码 / SSO）
workbuddy-gateway login -intl
workbuddy-gateway login -intl -auth workbuddy-intl.json
```

说明：

- 默认从 `WB001.json` 开始自动编号，与网页版共用规则。可用 `-auth` 指定路径。
- 国际站凭据写入 `edition: "intl"`，与国内站凭据可混挂在同一账号池。
- 用 `-auth` 指定原文件重新登录会覆盖该凭据并自动清除该账号的失效标记，无需重启服务（热加载会生效）。

---

## status

查看账号池状态，包含站点、冷却、额度与 Token 过期时间。

```bash
workbuddy-gateway status
```

输出示例：

```text
================== WorkBuddy 账号池状态 ==================
账号总数: 2

--- 账号 #1 ---
凭据文件:     workbuddy.json
站点:         国内站 (copilot.tencent.com)
用户昵称:     user-a
用户 UID:     uid-xxx
企业 ID:      (个人账号)
认证域名:     www.codebuddy.cn
冷却状态:     可用
Token 状态:   有效
过期时间:     2026-09-22 12:32:07 (剩余 119h30m0s)
```

---

## refresh

立即刷新所有账号的 Access Token（正常情况下由后台每 5 分钟自动检查，无需手动执行）。

```bash
workbuddy-gateway refresh
```

- 成功 / 失败 / 跳过（授权失效）会分别统计。
- 仅在上游明确确认会话失效时停止调度，凭据文件保留。

---

## monitor

前台实时监控，周期刷新展示「账号表格 + 模型统计附表 + 最近日志」，`Ctrl+C` 退出。

```bash
# 必须在 serve 的工作目录执行（读取 workbuddy-status.json）
cd /opt/workbuddy-gateway
workbuddy-gateway monitor

# 附加展示 systemd 服务最近日志（Linux）
workbuddy-gateway monitor -journal workbuddy-gateway

# 附加展示指定日志文件
workbuddy-gateway monitor -logfile /var/log/workbuddy-gateway.log

# 调整刷新间隔与日志行数
workbuddy-gateway monitor -interval 2 -lines 20
```

| 选项 | 默认 | 说明 |
|---|---|---|
| `-interval <sec>` | `3` | 状态刷新间隔 |
| `-journal <svc>` | 空 | 同时展示 `journalctl -u <svc>` 最近日志 |
| `-logfile <path>` | 空 | 同时展示指定日志文件末尾内容 |
| `-lines <n>` | `15` | 每次展示的日志行数 |

**账号表格**

```text
账号池: 共 2 个 | 可用 1 | 冷却 0 | 付费耗尽 1 | 过期 0 | 失效 0
+------+----------------+------------+--------+------------+---------------------+----------+----------+--------+------------+------------+------------+
| 序号 | 凭据文件       | 账号       | 站点   | 状态       | Token 有效期        | 总额度   | 已用     | 剩余   | 套餐       | 免费模型   | 模型冷却   |
+------+----------------+------------+--------+------------+---------------------+----------+----------+--------+------------+------------+------------+
| 1    | workbuddy.json | user-a     | 国内站 | 可用       | 2026-09-22 12:32:07 | 2300     | 1200     | 1100   | pro        | 2          | 0          |
| 2    | workbuddy2.json| user-b     | 国际站 | 付费耗尽   | 2027-09-05 01:57:00 | 1100     | 1100     | 0      | Pro试用    | 2          | 0          |
+------+----------------+------------+--------+------------+---------------------+----------+----------+--------+------------+------------+------------+
```

状态取值：`可用`、`登录失效`、`冷却`、`付费耗尽`、`已过期`、`失效`。`登录失效`优先于其他账号状态显示。

账号池表格和 CLI `monitor` 不再显示“免费模型”列，改为“签到”列；CLI `status` 的账号详情也展示签到。此改动不删除模型倍率、免费模型识别、实测账本或模型调度逻辑。

### 每日签到（国内站与国际站）：随机计划与当天状态

- 所有日期和执行窗口均按**北京时间 UTC+8**计算，与服务器本地时区、国际站所在地区时区均无关；国内站与国际站使用完全相同的调度逻辑。每个国内站或国际站个人账号每天独立随机生成首次计划（`08:00` 起、`09:30` 前）和失败重试计划（`09:30` 起、`10:00` 前）。
- 首次成功或上游明确返回“今天已签到”后，显示**已签**，当天不再请求；首次失败显示**失败**，仅到该账号的重试时间再发送一次。第二次仍失败则当天结束，不因网络错误、刷新状态、热加载凭据或重启增加次数。
- 未到计划时间或正在启动补签队列中等待时显示**待签**，执行时显示**签到中…**。没有发起请求且已错过窗口时显示**未签**。企业账号显示 `—`，状态文件异常时显示**未知**并暂停签到。
- 计划与次数保存在运行目录的 `checkin-state.json`，文件仅包含账号哈希和固定状态信息，不含 Token、UID、昵称或凭据正文。**请求前先落盘占用本次机会**，以免进程中断后重发原请求。请保留此文件，不要当作临时缓存清理；它已被 Git 忽略。
- **北京时间 08:00 前启动**：只恢复或生成随机计划，不立即签到。**08:00 起启动或重启**：仅把今天状态仍为待签、尝试次数为 0 的国内站或国际站个人账号放入启动补签队列；只有一个就立即执行，多个则首个立即执行，前一请求完成后至少间隔 1 分钟再执行后续账号，不并发补签。
- 启动补签不受首次随机窗口 `09:30` 的截止限制，但只处理北京时间今天，不跨日。已签、失败、上次执行中断或已标记未签的账号不会混入待签补签队列。若首次补签发生在 `10:00` 后且失败，当天不再重试；没有放宽原来的 `09:30–10:00` 失败重试窗口。
- 队列时间、已用次数及最近一笔补签时间都保存到状态文件；反复重启不会把剩余账号同时挤到当前时间。上一笔请求未完成时不会发下一笔；同一启动队列账号的失败重试也遵守至少 1 分钟间隔。运行中通过网页登录或热加载新增的个人账号，若当日尚未尝试签到，在调度器下一轮检查时直接尝试，不受首次窗口限制。当天已签、正在执行或已尝试的账号不会因重新导入而增加次数。
- 进程若在请求中退出，已占用的次数不退回：第一次结果未确认的账号只剩原定的一次重试；第二次结果未确认则当天不再尝试。状态损坏、无法落盘或北京时间倒退时采取保守保护，不发送新的签到，以避免重复。
- 在网页账号池点击「待签」或「未签」即可手动签到，不受早晨窗口限制。仅可用个人账号且当天仍有尝试次数时显示按钮。执行中和已签账号不可点击。提前签到成功后，当天原计划不会重复执行。手动和自动共用每日两次上限，跨日后旧按钮失效。
- 北京时间跨日后，昨日“已签”不再作为今天的成功。网页悬浮签到状态可以查看当天说明和计划时间。
- 次日计划在北京时间跨日后生成；当天任务全部结束且没有待执行计划时，下次时间留空，不伪造一个固定的“明早 08:00 签到”。
- 国内站每次尝试只发送一个领取请求；国际站每次尝试先发送一个只读状态探测，仅在活动开放且今日未签时再发送一个领取请求。不模拟聊天或完成其他活动；不在网络等待期间占用账号模型凭据锁。随机时间仅是调度方式，不代表平台对自动化活动的授权，也不保证免于风控。

#### 国际站两步签到契约

国际站个人账号使用与国内站不同的两步接口，参考同类项目的实现。请遵守[官方活动规则](https://www.workbuddy.ai/docs/zh/workbuddy/check-in-credits)。官方说明签到入口在桌面客户端，禁止使用脚本或接口刷取奖励，以下接口可能随上游版本变化。

1. 先 `POST /billing/meter/checkin-activity-status` 探测活动状态。只有 HTTP 2xx、业务码 `0`、`data.active=true` 且 `data.today_checked_in=false`（兼容 `todayCheckedIn`）时，才进入领取。
2. 再 `POST /v2/billing/meter/daily-checkin` 发送一次领取请求。HTTP 2xx 且业务码 `0` 记为**已签**；`data.credit_delayed=true` 表示领取成功但积分稍后到账，仍按已签处理。

- 活动未开放（`active=false`）记为**未签**，说明为「签到活动未开启，今日未领取」，不发送领取请求，也不进入失败重试。
- 领取返回 HTTP 400/409 且文案明确为已签到、已领取（或英文 already），以及 HTTP 2xx 的空结果 `null`，按幂等**已签**处理；其余业务码（如 `41000` 活动结束、`40901` 暂不可领取、`40100` 登录失效、`11140` 账号受限）记为**失败**，沿用当天一次重试。
- 领取返回 HTTP 429、业务码 `10001`、文案为「请求处理中」或「请求处理中，请勿重复操作」时，记为失败并说明上游正在处理同一笔领取；到重试时间先重新探测状态，若已签直接记为已签，不再重复领取。
- 状态响应缺失关键字段、响应无法解析、非 2xx 或网络错误均不发送领取请求。国际站与国内站共用同一个调度器与状态文件，账号哈希包含站点标识，同 UID 的两站账号互不影响。
- 每日签到只调用上述探测与领取接口，不模拟聊天、不发活跃上报、不代做成长任务；自然月累计 3/7/14 天阶梯奖励由上游随当天签到自动发放，本网关不单独领取。官方规则页面说明签到入口在桌面客户端，本功能按同类项目实测的账号签到接口实现，不依赖桌面客户端进程。

套餐取值：`Pro试用`（上游 `ProTrialStatus=1`）、`pro`（上游 `IsPaidUser=true`）、`免费`（其余，含识别不出）。

**模型统计附表**

```text
模型统计 (来源 live-api@2026-09-17 14:57):
+----------------------------+------------------+------------------+----------+----------+---------------+-----------------+------------+
| 模型                       | 国内倍率         | 国际倍率         | 可用账号 | 请求     | 平均首字(5h)  | 平均总耗时(5h)  | 总Token(M) |
+----------------------------+------------------+------------------+----------+----------+---------------+-----------------+------------+
| hy3                        | 0.00x            | 0.00x            | 8        | 3        | 1.9s          | 2.3s            | 0.12M      |
| deepseek-v4.1-flash        | 0.03x            | 0.00x            | 5        | 12       | 820ms         | 3.4s            | 1.75M      |
| hy4-preview                | 0.00x            | 收费(倍率未知)   | 8        | 4        | 1.3s          | 4.1s            | 0.00M      |
+----------------------------+------------------+------------------+----------+----------+---------------+-----------------+------------+
```

| 列 | 含义 |
|---|---|
| 模型 | 模型 ID |
| 国内倍率 | 国内站目录倍率与有效实测共同判定；已知正数倍率不因一次扣费而变成未知，目录标免费但实测扣费时显示 `收费(倍率未知)`，缺失信息不当作零 |
| 国际倍率 | 国际站同上 |
| 可用账号 | 当前可参与调度的账号数，包含允许受控探测的账号。停用、账号或模型冷却、额度阻断等都会减少该数字。上游返回 `14018` 表示积分用尽，免费模型也可能受限，额度恢复后解除阻断。 |
| 请求 | 客户端请求次数 |
| 平均首Token(5h) | 最近 5 小时内的有效首 Token 延迟（TTFT v2），只计完整响应且确有增量的步骤；按小时分桶、自动淘汰过期样本 |
| 平均总耗时(5h) | 最近 5 小时滚动窗口内的平均总耗时 |
| 总Token(M) | 进程启动后累计的上游 usage token，单位百万；优先 `usage.total_tokens`，没有则用 `prompt_tokens + completion_tokens`；上游未返回 usage 的请求不估算 |

---

## webui（网页控制台）

默认关闭。显式 `-webui` 后在 `gateway.webPort`（默认 `8316`）提供独立网页控制台，用于管理账号池开关、模型列表开关，查看和清理日志、预览及编辑 `config.json`、查看定时任务记录，并在「访问设置」页切换模型 API Key 校验或编辑端口。网页不展示凭据页面。它与模型 API 端口分离，未启用时管理端口不监听。

```bash
# 只有显式 -webui 才开启网页控制台；模型 API 仍监听 8317
workbuddy-gateway serve -webui

# 方式一：本机或 SSH 本地端口转发打开页面，一键生成管理 Key
ssh -L 8316:127.0.0.1:8316 root@服务器
# 浏览器打开
# http://127.0.0.1:8316/ui/

# 方式二：不打开页面，直接在服务器上手动设置管理 Key（建议 32 位随机字符串）
python3 - <<'PY'
import json, secrets, pathlib
p = pathlib.Path("/opt/workbuddy-gateway/config.json")
cfg = json.loads(p.read_text())
cfg.setdefault("gateway", {})["adminKey"] = secrets.token_hex(16)  # 32 字符
p.write_text(json.dumps(cfg, ensure_ascii=False, indent=2) + "\n")
print("已写入 gateway.adminKey，运行中的新版本约 1 秒热生效")
PY
systemctl restart workbuddy-gateway
```

| 项 | 说明 |
|---|---|
| 入口 | `GET /ui/`（独立管理端口，静态外壳不含任何数据） |
| 数据接口 | `GET /admin/api/status`、`/admin/api/models`、`/admin/api/logs`、`/admin/api/config`、`/admin/api/tasks`，**一律需要 `Authorization: Bearer <adminKey>`** |
| 写入接口 | `POST /admin/api/setup`（仅本机首次生成管理 Key）、`POST /admin/api/settings`（模型 API 鉴权与端口）、`POST /admin/api/api-key-create` / `api-key-delete` / `api-key-reveal`（模型 API Key 的新增、删除与显式查看明文）、`POST /admin/api/account-toggle` / `model-toggle`（账号/模型开关）、`POST /admin/api/credential-edit`（凭据 JSON）、`POST /admin/api/log-settings` / `log-cleanup`（保留设置与过期清理） |
| 页面 | 总览（用量趋势、账号池健康度与日志告警）、账号池（全局调度开关）、模型列表（启停开关，含停用模型）、日志（保留天数与清理）、配置（Key 脱敏预览；确认警告后可编辑完整配置，systemPrompt 正文直接展示）、定时任务（只读日志视图）、访问设置（鉴权开关、模型 API Key 列表与端口编辑）。网页不再提供凭据列表或编辑器 |
| 数据来源 | 复用 `serve` 的状态快照、完整模型目录、`logs/` 日志与本地配置/凭据文件；开关受控写入配置并应用原有调度过滤 |
| 定时任务 | 周期、启用状态、最近执行、完成时间、执行结果、下次预计执行与日志说明；仅展示、不触发任务或修改调度 |

#### 网页新增账号与删除凭据

账号池页顶部有「添加账号」，点开后：

1. 选择**国内站**或**国际站**；
2. 填**凭据名**，按目录中已有 WB 最大编号递增，例如已有 `WB003.json` 时默认填入 `WB004.json`。到 `WB999.json` 后从 001 起查找空号，已停用和等待扫码的编号也会跳过。旧版文件保留原名，不占用 WB 编号。只能改文件名，落地目录固定为程序运行目录（设置了 `-auth-dir` 时用该目录），页面不展示绝对路径；
3. 点「获取登录接口」，表单内直接显示**登录链接与二维码**，链接旁有「复制链接」按钮；
4. 手机扫码授权后，网关自动写入凭据、自动并入账号池并触发额度扫描，**不需要重启服务**。
5. 登录成功后，表单会清除旧二维码和链接，保留站点并自动填入下一个可用的凭据名。直接再点「获取登录接口」即可添加下一个账号。若扫码期间已手动填入其他文件名，页面保留该输入。

这条流程与命令行 `workbuddy-gateway login -auth <文件>`（国际站加 `-intl`）**复用同一套登录实现**，行为一致，不会出现两套逻辑漂移。登录会话有时限（国内站 5 分钟、国际站 15 分钟），页面会显示剩余时间；超时后提示登录链接已失效并停止轮询，点「关闭」也会停止轮询，两种情况都不写入任何文件。

账号表每行末列有「删除」按钮：确认后按该行的路径删除对应凭据、清理失效标记，并立即从账号池移除。历史统计与日志保留。不同目录下的同名凭据可以分别删除；路径不匹配时，只有能唯一确定目标的文件名才会被接受。目标必须在账号池中，文件名须符合 `WB001.json` 至 `WB999.json` 或 `workbuddy*.json`，目录和符号链接不能删除。

#### 只读定时任务与访问设置

- 「定时任务」通过只读 `GET /admin/api/tasks` 聚合 11 项后台任务。执行中和已知下次计划取自当前进程的 `logs/gateway-*.log`，扫描预算为 16 MiB，达到预算会明确提示。关闭 debug 仍会记录任务事件。
- 主动续期保活额外在 `logs/keepalive-result.json` 保留最近一次真实完成结果，重启后仍可查看，并标注「重启前」。升级后首次启动可从仍保留的普通日志恢复结果；启动续期补跑单独显示，不覆盖这条记录。没有实际记录时不推断成功；缺少主动续期计划日志时按当前配置推算下次时间并标注「推算」。
- 配置检查、凭据扫描、状态快照这三项高频任务，每 60 秒记录最近一次执行，实际变化/状态变化即时记录。任务页每 15 秒读取日志；周期性下次时间可按日志中的定时锚点推算，并标记“推算”，事件触发可能提前。一次性任务完成后不再安排下一次；过期且无法推算的计划等待新日志，不伪造执行结果。
- 网页凭据页和编辑器已移除，不再自动读取或展示完整凭据。原 `/admin/api/credentials` 与 `/admin/api/credential-edit` 后端接口暂保留兼容，仍受独立管理鉴权、同源、文件范围和版本冲突保护，网页不再调用。
- 网页标题及品牌文案使用「本地网关」，不再显示旧品牌名称；协议 Header、配置格式与数据字段保持兼容，不改写用户配置、日志或账号昵称中的原文。
- 「账号池」的「只显示可用账号」只保留状态为 `active` 且全局调度未停用的账号；「模型列表」的「只显示可用模型」只保留已启用且可用账号数大于 0 的模型。取消勾选可查看全部，筛选不改变调度、配置或历史统计。
- 两个筛选分别通过 Cookie 保存，刷新、退出再登录后恢复，默认不勾选。Cookie 只含 `0/1` 显示偏好，作用域为当前主机的 `/ui`，有效期一年，使用 `SameSite=Lax`，HTTPS 时加 `Secure`；Cookie 不保存任何 Key 或凭据，也不能用于登录。浏览器禁用 Cookie 时仍可筛选，但页面提示刷新可能无法记住状态。
- 后台刷新按账号/模型键局部更新表格，未变化的行、开关焦点及已展开详情保留；统计数据不变时复用图表。操作结果在右下角浮层显示，不挤动页面：成功提示约 5 秒后关闭，错误提示不会被无关轮询清掉，只在对应接口恢复或新操作提示替换时关闭。
- 「模型列表」国内 / 国际倍率后有 `!` 按钮，点击显示该倍率的**数据来源**、**更新时间**和一句**白话解释**（例如「官方接口给出的目录倍率」「官方促销已于 … 结束，接口仍返回 0.00x，该数值不可信」「上次真实探测结论：收费（尚未复测）」），其他来源按「其他记录」逐条给出一句解释。原始日志默认折叠在「原始日志（N 条，默认折叠）」里，需要时才展开，避免刷屏。
- 倍率无法确定具体数值（如「收费(倍率未知)」）时显示**如何刷新**。只有完整回复里的有效 `usage.credit` 才能更新实测结论；零积分还需要满足最小 Token 样本量。缺失 usage、极小零积分样本、失败或中断请求不覆盖已有来源。请求积分只能证明免费或收费，不能反推模型倍率。
- 详情里**不显示「状态：未知」这类字样**：该结论本身是实测过的，写「未知」会让人误以为从未检测；实际含义由「上次真实探测结论：收费（尚未复测）」和「如何刷新」表达。
- 倍率数值、详情和 CLI 模型表共用一套决策。目录刷新时间与价格规则变化时间分别保存：重复抓到相同价格不会取消已实测确认的冲突；真正的价格规则变化后，更早的实测仅作历史参考，后续有效请求可以重新确认免费或收费。
- 国内、国际分开判断，国际站 `-sg` 别名在目录合并、价格探测、持久化与详情里使用同一模型键。主官方目录优先于窄表与 npm 静态补缺，低优先级别名不能覆盖主目录倍率。
- 最近一次有效实测、精确积分与时间，以及目录的价格规则时间随 `wb-models-cache.json` 保存；普通日志删除、跨日或扫描窗口截断不影响这些来源。旧缓存和旧账号账本可直接加载；恢复历史账本时保留原观测时间，不补造具体积分、请求号或原始日志。缓存写入失败保留内存结论并显示警告，不阻断模型回复。
- 促销起止边界在读取时检查，不必等下一轮目录刷新。已知正数基础倍率可在促销结束后恢复；仅有固化的零价、没有可信原价时显示未知。促销前的免费样本不能无限延用；促销之后的新有效样本仍可重新确认。缺少折扣数值、展示型徽章和无效折扣不会被当成零价。
- 倍率来源接口 `GET /admin/api/rate-detail` 需要管理 Key，仅支持 GET。它仅读取现有来源，不触发目录刷新或模型生成。普通日志尾部扫描仍受 16 MiB 预算限制，原始证据扫描缓存 20 秒，但**倍率结论不随日志扫描缓存**。来源版本或促销时间阶段变化会刷新已展开详情，避免浏览器缓存旧倍率。
- 原始日志没有命中时分别说明“扫描未覆盖”“日志不可读”或“日志可能已清理”，不再据此判断模型未调用。仅有历史普通日志时保留查看证据的入口，但历史数值不冒充现价。连目录与有效实测也都没有时显示“暂未找到倍率来源”。
- 价格相关日志全部写入**普通日志**（`logs/gateway-YYYY-MM-DD.log`），不依赖 `debug.enabled`；调试日志关闭时这些记录仍然存在。日志只记录模型名、站点、倍率、credits、促销时间与账号文件名，不记录令牌。
- 「访问设置」可编辑 `gateway.apiPort` / `gateway.webPort`，保存调用原来的 `POST /admin/api/settings`。配置端口与实际监听端口分别显示，修改后**立即热切换**；新监听全部绑定成功后才关闭旧监听，已有连接和流式请求不会被主动中断。页面本身若在旧 Web 端口打开，需用新端口重新打开；显式 `-port` 仍优先于配置。
- 「配置」页点击「编辑配置」后先展示风险警告，确认后通过 `GET /admin/api/config-edit?acknowledged=1` 加载真实原文（包含 Key）；仅通过可信网络、HTTPS 或 SSH 转发使用。编辑器不把正文保存到浏览器存储，离开配置页、退出编辑或会话失效时清除原文，未保存修改需确认丢弃。
- 「校验并保存」通过 `POST /admin/api/config-edit` 提交 `content`、读取时的 SHA-256 `revision` 和 `acknowledged: true`。配置最大 1 MiB，必须是符合既有字段及类型规则的单个 JSON 对象；拒绝将 `[REDACTED]` 当作 Key。读取后被其他网页操作或服务器修改过的配置返回 `409`，不覆盖新版本；网页保留输入供核对，重新加载前提示丢弃未保存修改。
- 保存完整配置等效于直接修改服务器文件：`config.json` 内的全部字段都会热应用，包括监听端口；日志保留规则可能触发不可撤销的删除。管理 Key 改变后退出旧会话、要求重新登录；清空管理 Key 需额外确认并提交 `confirmAdminKeyRemoval: true`，之后需在服务器本机重新设置。配置写入、端口绑定或热应用失败会尽力恢复旧文件与旧监听，日志只记录阶段、结果和长度，不记录正文或 Key。
- 「日志」页通过 `GET/POST /admin/api/log-settings` 读写 `logs.retentionDays`，通过 `POST /admin/api/log-cleanup`（空 JSON 对象）清理过期日志，返回删除数量、回收字节、正在写入跳过数量与失败数量。
- 所有新接口均需要独立管理 Key，并复用同源校验和 TraceID 落盘审计；模型 API Key 不能编辑凭据、修改端口或清理日志。

- 未启用 `-webui` 时，管理端口不监听，`/ui` 与 `/admin/api/*` 也不注册路由。
- **管理 Key 的两种设置方式**（二选一即可）：
  1. **页面一键生成**：`adminKey` 为空时，在服务器本机、或用 SSH 本地端口转发（`ssh -L 8316:127.0.0.1:8316 用户@服务器`）后访问 `http://127.0.0.1:8316/ui/`，点击生成 32 字符随机 Key；Key 写入 `config.json` 并**仅在弹窗中展示一次**。远程（非本机）访问不能触发一键生成，避免他人抢先生成；但远程仍可用已设置好的 Key 登录。
   2. **手动编辑配置文件**：直接在服务器上编辑 `config.json`，把 `gateway.adminKey` 设为你自己的随机字符串（建议 32 位），保存后约 1 秒生效。此方式不需要本机访问，也不需要页面操作；登录时填写该字符串即可。
- `/admin/api/logs` 只允许读取 `logs/` 下命名受限的普通、调试、部署和前端审计日志，拒绝任意路径与目录穿越；返回日志先做秘密值脱敏，且单次读取有约 1 MiB 的扫描预算，超长单行会被省略。
- 前端为原生 HTML/CSS/JS，通过 `go:embed` 嵌入二进制，无额外构建步骤与运行时依赖；管理 Key 只保存在当前标签页的 `sessionStorage`，验证成功后才保存。
- 状态快照缺失或损坏时接口返回 `503`，页面保留上次数据并提示，不会把读取失败显示成零账号。

---

## 上游会话请求头（v1.14.19）

网关参照 WorkBuddy 5.8.4 官方客户端的会话／轮次／消息标识语义，为每次模型调用补齐
`X-Conversation-ID`、`X-Conversation-Request-ID`、`X-Conversation-Message-ID`。
国际站带工具声明的请求此前可能触发 `11128 conversation id missing`；这项兼容不关闭工具或思考，
也不改变提示词、输出预算和原有鉴权指纹。

- 三个协议入口（Chat Completions、Responses、Anthropic Messages）、流式与非流式聚合、
  国内与国际站都经过同一出站路径；手工 `probe` 和后台价格探测也有统一兜底。
- 优先读取客户端 `X-Conversation-ID`，再读取 `X-Session-ID`、
  请求顶层或 `metadata` 内的 `conversation_id`／`conversationId`／`session_id`／`sessionId`。
  合法 UUID 沿用；其他有效会话键按调用方隔离后生成稳定 UUIDv5。过长或带控制字符的键忽略。
- `X-Conversation-Request-ID` 与 `X-Conversation-Message-ID` 可由客户端提供，
  也可通过顶层或 `metadata` 的同名下划线／驼峰字段提供；缺失时独立生成。
  新生成的消息 ID 采用客户端主路径的 32 位无连字符 UUID 格式。
- 同一个逻辑 HTTP 请求的安全网络重试、跨账号／站点回退复用全部三个标识。
  新 HTTP 请求的轮次与消息标识默认重新生成。**没有显式会话键时，每个 HTTP 调用独立生成会话**，
  不会根据提示词、用户名或模型名猜测会话归属；需要跨轮稳定会话时请显式提供会话键。
- 仅生成或规范化请求头，不记录原始会话键、请求正文或令牌；不向登录、续期、额度查询接口添加这些头。

## probe

免费 / 收费属性按「账号（含站点）+ 模型」学习，只有该账号真正请求过该模型才会写入账本。默认调度优先使用有余额账号，**余额耗尽的账号几乎不会被选中，也就学不到属性**。`probe` 用于主动补课。

> 注意：额度耗尽的账号会被上游整体拒绝（`14018 Credits exhausted`），此时连免费模型也会失败。要验证某模型是否免费，请使用**额度未耗尽**的账号。

```bash
# 探测全部账号，每个账号取模型目录前 5 个模型
workbuddy-gateway probe

# 只探测指定账号
workbuddy-gateway probe -auth workbuddy4.json

# 指定模型
workbuddy-gateway probe -auth workbuddy4.json -models hy3,deepseek-v4.1-flash

# 指定数量上限（默认 5，上限 50）
workbuddy-gateway probe -auth workbuddy4.json -limit 8
```

| 选项 | 默认 | 说明 |
|---|---|---|
| `-auth <path>` | 全部账号 | 只探测指定凭据（文件名或路径均可） |
| `-models <m1,m2>` | 目录前几个 | 指定要探测的模型 |
| `-limit <n>` | `5` | 未指定 `-models` 时探测的模型数量，上限 50 |

输出示例：

```text
正在请求 http://127.0.0.1:8317/admin/probe（账号=workbuddy4.json，模型=hy3）...

账号                   站点   模型     结果     credit  tokens  说明
workbuddy4.json        intl   hy3      paid     0.42    820     usage.credit=0.42，收费

汇总: paid=1
```

结果状态：

| 状态 | 含义 |
|---|---|
| `free` | `usage.credit=0` 且 `total_tokens ≥ 100`，已学习为免费 |
| `paid` | `usage.credit > 0`，已学习为收费 |
| `unknown` | 未返回 `credit`，或 `credit=0` 但样本过小 |
| `quota` | `14018` 额度耗尽，记为该账号该模型收费并阻断该模型 |
| `rate_limited` | `6004` 模型级限流，只冷却该模型 |
| `auth_failed` | 授权失效（probe 不会自动禁用账号） |
| `skipped` | 账号失效或无凭据 |
| `error` | 网络 / 协议错误 |

> 原理：`probe` 作为客户端调用运行中服务的 `/admin/probe`。账本保存在 `serve` 进程内存中，独立进程直接写状态文件会被服务快照覆盖，因此探测必须由运行中的服务执行。该接口仅接受回环来源；模型 API 启用 Key 校验时同样需要携带 `gateway.apiKeys` 中的任意一条 Key（旧字段 `gateway.apiKey` 亦可）。

---

## reset

清空**除登录凭据以外**的全部本地数据，并重新拉取模型与倍率。

```bash
workbuddy-gateway reset
```

清理范围：

- `workbuddy-status.json`（账号与模型状态快照）
- `wb-models-cache.json`（模型目录、倍率规则时间、价格探测结论与最近有效实测来源）
- `*.disabled` / `*.json.disabled`（授权失效标记）
- `logs/`（运行日志）

保留：`WB001.json` 至 `WB999.json` 或 `workbuddy*.json` 登录凭据。

清理后会立即重新拉取模型目录与倍率。账号账本同时存在于 `serve` 进程内存中，若服务正在运行，请重启使其同步归零：

```bash
systemctl restart workbuddy-gateway
```

---

## version / help

```bash
workbuddy-gateway version    # 输出 WorkBuddy Local Gateway vX.Y.Z
workbuddy-gateway help       # 输出完整帮助
workbuddy-gateway -v         # 同 version
workbuddy-gateway -h         # 同 help
```

---

## 多账号池

三种配置方式：

```bash
# 方式一（推荐）：自动发现
# 把多个凭据文件放进工作目录，无需任何参数
workbuddy-gateway serve

# 方式二：-auth 逗号分隔
workbuddy-gateway serve -auth workbuddy.json,workbuddy2.json

# 方式三：-auth-dir 目录
workbuddy-gateway serve -auth-dir ./auths
```

行为说明：

- **账号选择**：免费站点优先，收费候选按剩余积分从高到低选择，同分轮询。
- **429 冷却**：`6004` 只冷却触发模型；无法归因到模型的 429 才进入账号级冷却，冷却到期自动恢复。
- **登录失效**：上游明确返回 `12153` / `invalid_grant` / `refresh token revoked` 等失效信号时，停止调度并写 `*.disabled` 标记，保留凭据文件。HTML、空响应或无明确失效信号的 401/403 不会停用账号；模型转发可以在本次请求内尝试其他可用账号。
- **额度耗尽**：`剩余=0` 标记「付费耗尽」，仍可服务已确认免费的模型。
- **热加载**：默认每 5 秒扫描，新增 / 更新 / 删除凭据免重启。解析失败会在下轮重试；同一文件的相同错误不会每次扫描都重复写入明细。
- **并发控制**：默认同一凭据账号最多同时处理 4 条模型请求，全局不限。所有模型 API 共用下述限额，凭据维护仍使用独占保护，不会因放开模型并发而同时刷新令牌。

### 单账号与全局并发

```json
{
  "concurrent": {
    "MaxAcc": 4,
    "MaxGlobal": 0
  }
}
```

| 配置 | 默认值 | 说明 |
|---|---|---|
| `MaxAcc` | `4` | 每个凭据账号可同时执行的模型请求数；正整数生效，0、负数、缺省或空值回退 4 |
| `MaxGlobal` | `0` | 全部账号合计的模型请求上限；正整数生效，0、负数、缺省或空值表示不限 |

- 缺少配置文件时，首次启动自动生成含本段的默认文件。升级后首次启动会补齐旧文件缺失的本段及其中缺失字段；已有值、账号规则、Key 和身份配置不覆盖。
- `concurrent` 为 `null`、空字符串、空对象，或字段为 `null`、空字符串、非整数/错误类型时，按各字段默认值运行，不影响其他有效配置。未知字段名仍会被配置校验拒绝，避免拼写错误悄悄失效。
- 修改文件后由原有配置监视器自动热加载（每秒检查）；网页保存完整 JSON 也会立即应用。不需要重启。
- 扩容唤醒正在排队的请求；缩容不强行取消已有请求，等待占用自然降到新上限后再放行。热加载不会重建计数器，不会产生额外名额或释放错位。
- 一条请求必须同时满足单账号和全局上限才准入；等待繁忙账号时不占用全局名额。客户端取消排队后不会继续向上游发送。
- 并发名额从准入一直占用到上游响应体读完、关闭或取消，**包含整个流式响应**，不是仅限制“发送到收到响应头”阶段。安全重试、换号、异常结束均释放对应名额。
- 本限制覆盖 Chat Completions、Responses、Messages 三个模型 API 的共享上游调用；后台额度、签到和凭据维护不计入模型并发。
- 未新增排队超时配置：仍在等待的请求会等到有名额或客户端取消；上游超时继续使用 `upstream` 段。实际可承受并发取决于模型、上下文长度、账号和上游负载；提高上限不保证不会出现 429。

---

## 模型列表与倍率

**列表来源**：实时接口 `GET {Base}/v2/enterprises/personal/models` 与 npm 包静态目录，按模型 ID 去重、**接口优先**。

```text
两路都成功  → 合并去重
一路成功    → 使用成功那路
两路都失败  → 使用本地缓存 wb-models-cache.json
失败且无缓存→ 该站点本轮不展示模型（不影响模型调用）
```

**免费站点优先**：若某模型出现「一个站点免费、另一个站点收费」，调度优先使用免费站点的账号，直到该站点账号全部不可用（冷却 / 耗尽 / 失效）才回退到另一站点；两个站点都免费时保持轮询。

**收费账号选择**：两站收费或免费站点无法调度时，经过名单、冷却、额度阻断和本次已尝试账号过滤，在普通候选中有收费记录或收费目录依据时，优先选择剩余积分最高的账号。没有收费依据时保留轮询。不限量优先于有限余额，未知余额排最后，同分轮询。每次选号重新比较，冷却结束即可重新参与。零余额免费调用和受控探测维持原顺序。

调度余额为最近成功查询的余额减去此后已收到的有效 `usage.credit`，跨模型累计，下次成功查询时校准。估算只在内存中使用，网页仍展示查询值。未结算请求、缺失用量及查询与结算重叠时可能产生短暂偏差。

**倍率**：

```text
1. 促销生效中：生效倍率 = credits × factor（factor=0 → 0.00x）
2. 促销已过期：接口 credits 不可信（上游常把促销价固化进 credits），
   探测出结果前显示 -，随后由实测决定
3. 模型不在接口目录中：同样交由实测决定
4. 无促销且 credits 有值：直接展示该倍率
```

**价格探测（默认关闭）**：仅显式传入 `-allow-price-probes` 才开启后台探测，优先选择有余额的同站点账号，余额未知时也可能使用。它会发起真实生成请求（`max_tokens=300`），可能消耗积分；频率 / 批量限制不等于积分预算，目前没有累计积分消耗上限。

默认关闭只影响后台主动探测：目录刷新照常获取官方价格及促销时间；正常客户端请求照常根据 `usage.credit` 学习收费 / 免费（零积分且总 token 数至少 100 才认定免费）。显式 `probe` 命令仍可主动实测，同样可能消耗积分。

```text
探测免费 → 展示 0.00x；仍符合候选条件时，至少间隔 12 小时复测
探测收费 → 展示 收费(倍率未知)；仍符合候选条件时也可能再次探测
14018 / 无 usage.credit / 样本过小 → 不覆盖，保持未知
```

探测调度（仅显式开启后生效）：

| 时机 | 说明 |
|---|---|
| 服务启动 | 启动后约 20 秒执行首轮 |
| 首次 / 重置后 | 单轮最多 30 个，快速补齐结论 |
| 收敛后 | 单轮最多 5 个，每模型 12 小时最多一次 |
| 待探测未清空 | 用 2 分钟短间隔追赶，清空后回到 30 分钟 |
| 目录刷新成功 | 立即触发一轮 |
| 凭据变化 | 立即触发一轮（含「原本没有某站点账号、后来加入」的情况） |

仅探测被实际请求过、或接口明确需要确认的模型，避免无谓消耗额度。

`/v1/models` 响应头 `X-Model-Source` 与 `/health` 的 `model_source` 会标注目录来源。

### 模型能力扩展字段

`/v1/models` 的每条模型在目录确有可信数据时会附带能力字段；**未知一律省略，不做 1M 之类兜底**，避免下游按错误窗口预留上下文：

| 字段 | 含义 |
|---|---|
| `context_length` | **模型能力上限**，取上游 `maxInputTokens`（缺失时回落 `maxAllowedSize`）。决定上游接受多少输入。 |
| `max_output_tokens` | 输出上限，取上游 `maxOutputTokens`。 |
| `default_context_length` | **客户端默认预算**，取上游 `contextWindow.defaultLength`。它只决定客户端自己从多少 token 开始压缩，**不是**能力上限。 |
| `context_length_options` | 客户端可选档位，取上游 `contextWindow.supportedLengths`（≥2 档才给出，升序）。 |
| `capabilities_by_site` | 仅当国内站与国际站对同一模型的声明不一致时给出，按站点列出上面四个字段。 |

要点：

- `context_length`（能力上限）与 `default_context_length`（默认预算）语义不同，必须分开看。以 `deepseek-v4.1-flash` 为例：上限 1000000、默认预算 300000、可选档位 300000 / 600000 / 1000000。
- 同名模型可能由国内站或国际站账号分别服务，能力不一定相同。**不一致时不取最大值冒充**：顶层标量留空，改为在 `capabilities_by_site` 给出分站点明细，避免下游按较大值预留而实际被路由到较小窗口的账号。
- 这些字段只描述能力，**不注入上游请求参数、不截断消息，也不改变现有输出预算（`max_tokens`）逻辑**。客户端实际发多少上下文，仍由客户端自己的压缩策略决定。
- 目录刷新时日志会输出一条 `[模型能力]` 覆盖统计（各站点有上限／有档位／有输出上限的模型数），便于核对哪些模型缺数据。

---

## 用量与性能统计（stats.json）

网关在**程序工作目录**维护一份可选的 `stats.json`，记录按凭据分组的用量事实，供网页控制台「总览」页展示。

### 记录内容

| 内容 | 说明 |
|---|---|
| 账号模型账本 | 每个凭据的 `ModelStates`（按模型隔离的成本、额度阻断、冷却、最近观测时间），键由「凭据文件 + 站点 + UID + 企业 ID」派生 |
| 逐次账号调用 | 完成时间、模型、HTTP 状态、是否完整、输入／输出／总 Token、缓存读取、`usage.credit`、总耗时、首字耗时 |

**不记录**：访问令牌、刷新令牌、请求或响应正文、提示词、账号昵称。

### 统计口径

- **按实际上游账号调用统计**：一次请求触发多次账号调用（失败重试、额度耗尽换号）时，每个被调用的账号各记一条。未选到账号就被拒绝的请求（鉴权失败、参数错误、模型被禁用）不计入任何账号。
- **积分只取 `usage.credit`**，不用「账号余额差」推算，避免把并发请求和额度刷新算成消耗。
- **缺失的 usage 记为空样本，不是零消耗**：接口返回 `—` 和「Token 1/2 请求有样本」这样的覆盖数，0 与未知可以区分。
- **缓存读取已包含在输入 Token 内**，单独展示但不重复累加。
- **首 Token 耗时（TTFT v2）**：从网关请求入口开始，到解析出首个非空文本、推理或有效工具调用增量结束；心跳、角色声明、空内容、usage、finish、DONE 不计入。工具名称或非空参数增量计入，单独工具 ID 不计入。三个协议的流式／非流式、普通日志、CLI 与网页使用同一测量结果，截断或取消的请求不进入 TTFT 平均。
- **完整性判定**：只由上游流本身决定——读取出错或没有结束原因都不计；已确认完整结束后，客户端收到 `[DONE]` 就断开连接属于正常行为，不再因为事后看到请求 Context 已取消而丢弃该次首 Token 样本（v1.14.9 修复）。
- **与 dsh 的边界**：采用相同的有效增量判据，但网关起点是收到 HTTP 请求（拿不到 dsh 的 `step/start`），无法计入客户端前置耗时；网关仍按所选时间／账号／模型汇总所有调用，包括辅助请求，不是 dsh 单个会话的平均。非流式时测量上游生成的首 Token，而非客户端收到完整 JSON 的时刻。
- **历史兼容**：新请求记录带 `ttftMetric: "first_token_v2"`。旧记录的首响应体耗时保留但不参与新 TTFT 平均；Token、积分和历史总耗时仍正常汇总，网页显示被排除的旧口径样本数。新记录的总耗时也以网关请求入口计时，避免排队后出现首Token比总耗时更大的口径冲突。
- 时间维度按 **UTC+8 日历**：小时对齐整点，**周从周一开始**，月按自然月。请求耗时图里柱形是首 Token、折线是总耗时，每个模型各自一条柱和一条线，只平均该模型自己的调用，不把不同模型合成一条。某个模型在某个时间桶没有调用时，柱形不画，折线跨过空桶连接相邻样本，**不伪造 0ms**；鼠标悬浮可查看该时间桶的逐模型读数。上方摘要卡里的平均总耗时和平均首 Token 仍是当前范围内全部调用的平均值。
- 小时图的悬浮提示显示完整日期、小时和 UTC+8。总览仅汇总完成时间截至本次查询服务器时间的请求，当前小时显示截至查询时的用量。
- 小时、日、周、月均可查询连续一年，起止日期都计入。例如 2026-01-01 至 2026-12-31 共 8,760 小时，2024 全年共 8,784 小时。超过一年或日期倒置时，图表沿用上次成功查询的日期和数据。
- **只统计本功能启用后的请求**，不回溯历史日志，也不补造数据。

### 网页总览页

「总览」页的「用量与性能」提供六张摘要卡，依次为总消耗 Token、总剩余积分、总消耗积分、账号调用次数、平均总耗时和平均首 Token 耗时。

**总剩余积分**按统计范围（全局、国内站、国际站或单个凭据）汇总当前账号池最近查询到的余额。部分账号余额未知时，只合计已知余额并显示查询覆盖数。全部未知或账号已移除时显示「—」。范围内有不限额账号时显示「不限」，下方另列有限额度账号的余额合计。

统计粒度（小时、日、周、月）、起止日期和模型只影响历史用量。下方展示用量趋势（Token 折线和积分柱形）、按模型区分的耗时趋势（总耗时折线和首 Token 柱形）以及模型用量排名。页面会记住最近的筛选条件。

排名表与图表使用同一套时间范围和账号过滤：只列出所选范围内**确实有调用**的模型，按总 Token 降序排列（Token 未知时按请求数降序），用量最多的排第一；没有调用的模型不出现。表内同时给出请求数、完整／失败、输入／输出、缓存读取、积分、平均耗时、平均首字与数据覆盖数。

图表为页面内原生 SVG，不加载任何外部图表库。用量图把 Token（折线，左轴）和积分（柱形，右轴）放在同一张图里，两者量级不同所以分左右刻度；已经开始且没有 Token 样本的时间桶按 0 连接，便于观察空闲时段。尚未开始的时间桶按统计接口返回的服务器时间判断，两图均不画点、线、柱，也不补 0；保留完整且对齐的时间轴，悬浮显示「未到该时间」及四项「—」。当前正在进行的时间桶正常展示；旧接口没有服务器时间时回退浏览器时间。耗时图的柱形是首 Token、折线是总耗时；图例与排名表使用同一批模型，并跟随当前时间和账号范围，没有调用的模型不画。两图共用绘图区边距和日期刻度，悬停任一图时同一条虚线贯穿两图及卡片间隔，浮层统一展示该时间桶的总 Token、积分、平均总耗时和平均首 Token；平均耗时采用当前时间/账号范围的汇总值，分模型曲线仍保留各模型自己的样本。空闲桶用量为0，有请求但缺失usage时浮层显示未知；耗时图跨空桶连接折线，但不会把缺失样本伪装成0ms。交互起止使用同一TraceID写入日志，不记录鼠标坐标、指标数值或凭据，也不会逐像素上报。

图表悬浮覆盖整个双图区，包括绘图区、横轴文字、标题、卡片留白和两图之间的间隙；在间隙中移动时按距离选择较近的图展示浮层，虚线与四项读数继续跟随同一时间位置，不会停在上一次进入绘图区的位置。离开整个双图区才隐藏联动提示。图表悬浮使用两图共用的 `requestAnimationFrame` 队列：同一帧内只处理最后一次鼠标位置；同一时间桶内不重建浮层内容、不重复读取浮层尺寸或更新命中点。浮层与贯穿虚线用 `transform` 移动；每帧先读取两图几何信息再更新显示，未激活图不测量隐藏浮层。离开图表、取消操作、切换页面、退出登录或重绘时会取消待绘制事件，避免旧浮层重新出现。交互审计仍仅记录开始和结束，不逐次记录鼠标移动。

### 总览运行状态：健康度与账号日志告警

运行状态区域不再重复展示账号数量和分站点数量卡片，改为左侧健康度、右侧日志告警；账号池页继续保留详细状态。该区块已移到总览最上面：先看健康度与告警，再看用量与性能。

- **健康度 = 可用且未全局停用的账号 / 账号池全部账号 × 100%**。主动停用的账号仍在分母内；全部可用显示 `100%`，部分可用向下保留一位小数。无账号或状态快照过旧时显示 `—`，不伪装成全健康。
- 健康度描述账号级状态，不是某个模型的可调用率；单模型冷却不等同于整个账号失效。
- 告警来自 `logs/gateway-YYYY-MM-DD.log`，兼容既有冷却/额度耗尽/失效/停用日志，并增加 `[账号状态]` 结构化记录。仅在启动或状态变化时记录，包含 TraceID，不写凭据、Token 或上游错误正文。
- 只显示**当前快照仍异常且找到对应日志**的记录，同账号同类别去重；恢复后的历史异常不继续显示。找不到日志时会提示缺失，不编造记录。
- 告警按**日志时间倒序，最新在上**；严重程度只用于颜色和标签，不影响位置。时间相同按账号文件名、告警类别稳定排序。
- 恢复后自动消除的是对应的异常类别，不是删除该账号所有告警。例如额度恢复但账号仍被手动停用时，仅移除「积分用尽」，保留「账号停用」。这不是即时推送：快照和总览通常各约 3 秒刷新；额度恢复还需先被后台额度查询发现（默认每 5 分钟查询一轮）。日志扫描缓存 10 秒不阻止用最新快照剔除已恢复项；网络或读取失败时会保留旧结果并提示。
- 登录失效、账号失效显示红色「紧急」，账号过期、积分用尽显示橙色「重要」，账号冷却、账号停用显示淡黄色「注意」，单模型冷却显示蓝灰色「提示」。
- 单模型冷却告警的标题显示具体模型，右侧显示「冷却至 YYYY-MM-DD HH:mm:ss」。告警时间统一按**北京时间（UTC+8）**显示，模型冷却到期后自动消除。
- 日志读取总预算 4 MiB，扫描结果短缓存 10 秒，列表最多 100 条。达到范围上限或日志缺失时给出提示；日志读取失败保留旧列表并标明失败，不影响健康度查询或模型调用。
- `/admin/api/account-alerts` 只读且需要管理 Key，不能通过该接口改变账号状态。

### 鲁棒性

- `stats.json` **不存在时静默从空统计启动**，首次有数据后自动尝试落盘。
- **无法写入**（权限不足、磁盘满、路径被占用）时降级为「仅内存」：继续统计和展示，网页显示「仅内存 · 未落盘」，后台每 5 秒自动重试，**不阻塞、不中断模型请求**。
- **文件损坏或不是普通文件**（例如被替换成符号链接或目录）时**保留原文件不覆盖**，同样降级为仅内存，避免把用户数据覆盖掉。
- 落盘采用「同目录临时文件 → `fsync` → 原子重命名」，权限 `0600`；进程收到停止信号时会先冲刷一次。
- 文件有安全大小上限；超出后停止写入并保留内存统计。

> 该文件含账号标识与用量数据，已被 `.gitignore` 忽略，请勿提交或公开分享。

---

## 客户端接入

网关启动后服务地址为 `http://127.0.0.1:8317/v1`。

curl：

```bash
curl -N -s http://127.0.0.1:8317/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model":"hy4-preview","messages":[{"role":"user","content":"你好"}],"stream":true}'
```

Python OpenAI SDK：

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8317/v1", api_key="none")
resp = client.chat.completions.create(
    model="hy4-preview",
    messages=[{"role": "user", "content": "写一个快速排序"}],
)
print(resp.choices[0].message.content)
```

Claude Code（Anthropic 协议直连，免外部翻译层）：

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:8317
export ANTHROPIC_API_KEY=你的模型APIKey   # config.json 未开启 apiKeyEnabled 时随意填
claude
```

> 网关在 `/v1/messages` 入口完成 Anthropic → Chat 双向转译：思维链回译为 `thinking` 内容块、
> `tool_calls` 回译为 `tool_use`、`finish_reason` 映射 `stop_reason`（`tool_calls→tool_use`、
> `length→max_tokens`），并复用账号池轮询、工具序列自愈与 WAF 脱敏管线。
> 模型名直接填网关 `/v1/models` 列表中的 ID。

DSH（`~/.dsh/settings.yaml`）：

```yaml
llm-pi-ai:
  providers:
    workbuddy-local:
      baseURL: http://127.0.0.1:8317/v1
      apiKeyEnv: LOCAL_API_KEY   # 任意字符串即可
      api: openai-completions
      models:
        - id: hy4-preview
          contextWindow: 1000000
          maxTokens: 128000
```

---

## 各平台部署

### Windows

1. 从 [Releases](https://github.com/CangShui/workbuddy-gateway/releases) 下载 `workbuddy-gateway-windows-amd64.exe`。
2. 在 PowerShell / CMD 中进入文件所在目录：

   ```powershell
   .\workbuddy-gateway-windows-amd64.exe login
   .\workbuddy-gateway-windows-amd64.exe serve -port 8317
   ```

3. 开机自启：`Win+R` → `shell:startup`，把 exe 快捷方式放入启动文件夹，并在快捷方式“目标”后追加 `serve`。

### Linux

```bash
# x86_64
wget https://github.com/CangShui/workbuddy-gateway/releases/latest/download/workbuddy-gateway-linux-amd64
sudo install -m 755 workbuddy-gateway-linux-amd64 /usr/local/bin/workbuddy-gateway

# ARM64
wget https://github.com/CangShui/workbuddy-gateway/releases/latest/download/workbuddy-gateway-linux-arm64
sudo install -m 755 workbuddy-gateway-linux-arm64 /usr/local/bin/workbuddy-gateway

workbuddy-gateway login
workbuddy-gateway serve -addr 127.0.0.1 -port 8317
```

#### systemd 服务（推荐）

创建 `/etc/systemd/system/workbuddy-gateway.service`：

```ini
[Unit]
Description=WorkBuddy Local Gateway (CodeBuddy OpenAI-compatible proxy)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=/opt/workbuddy-gateway
ExecStart=/opt/workbuddy-gateway/workbuddy-gateway serve -addr 0.0.0.0 -port 8317
Restart=on-failure
RestartSec=5
User=root
NoNewPrivileges=true
ProtectSystem=full
ProtectHome=false

[Install]
WantedBy=multi-user.target
```

部署与启动：

```bash
sudo mkdir -p /opt/workbuddy-gateway
sudo cp workbuddy-gateway /opt/workbuddy-gateway/
sudo /opt/workbuddy-gateway/workbuddy-gateway login
sudo systemctl daemon-reload
sudo systemctl enable --now workbuddy-gateway
sudo systemctl status workbuddy-gateway
sudo journalctl -u workbuddy-gateway -f
```

> `WorkingDirectory` 决定自动发现的凭据目录。把多个凭据文件放进该目录即可组成账号池，新增 / 更新 / 删除会自动热加载。

常用运维：

```bash
sudo systemctl restart workbuddy-gateway
sudo systemctl stop workbuddy-gateway
sudo systemctl disable workbuddy-gateway
```

对外开放时（例如局域网其他设备）把 `-addr` 改为 `0.0.0.0`，并在 `config.json` 中开启模型 API Key 校验：

```json
{"gateway":{"apiKeyEnabled":true,"apiKeys":[{"apiKey":"sk-changeme","label":"对外访问"}]}}
```

（旧写法 `{"gateway":{"apiKeyEnabled":true,"apiKey":"sk-changeme"}}` 仍然可读，下次从「访问设置」页保存时会自动改成上面的数组形式。）

```ini
ExecStart=/opt/workbuddy-gateway/workbuddy-gateway serve -addr 0.0.0.0
```

### macOS

1. 下载 `workbuddy-gateway-darwin-arm64`（Apple Silicon）或 `workbuddy-gateway-darwin-amd64`（Intel）。
2. 移除隔离属性：

   ```bash
   chmod +x workbuddy-gateway-darwin-arm64
   xattr -d com.apple.quarantine workbuddy-gateway-darwin-arm64 2>/dev/null || true
   ```

3. 登录与启动：

   ```bash
   ./workbuddy-gateway-darwin-arm64 login
   ./workbuddy-gateway-darwin-arm64 serve
   ```

4. 开机自启（launchd）：创建 `~/Library/LaunchAgents/com.workbuddy.gateway.plist`：

   ```xml
   <?xml version="1.0" encoding="UTF-8"?>
   <!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
   <plist version="1.0">
   <dict>
     <key>Label</key><string>com.workbuddy.gateway</string>
     <key>ProgramArguments</key>
     <array>
       <string>/path/to/workbuddy-gateway-darwin-arm64</string>
       <string>serve</string>
       <string>-port</string><string>8317</string>
     </array>
     <key>RunAtLoad</key><true/>
     <key>KeepAlive</key><true/>
     <key>WorkingDirectory</key><string>/path/to/workbuddy-gateway-dir</string>
   </dict>
   </plist>
   ```

   ```bash
   launchctl load ~/Library/LaunchAgents/com.workbuddy.gateway.plist
   ```

---

## 安全提示

- `WB001.json` 至 `WB999.json` 或 `workbuddy*.json` 包含真实访问凭据（Access Token / Refresh Token），**严禁提交到 Git 或公开分享**；本仓库 `.gitignore` 已排除。
- 网关默认只监听 `127.0.0.1`。需要局域网 / 公网访问时改用 `-addr 0.0.0.0`，并在 `config.json` 中开启模型 API Key 校验（`gateway.apiKeyEnabled`），或置于反向代理之后。
- `config.json` 中的 `gateway.adminKey` 与 `gateway.apiKeys`（旧字段 `gateway.apiKey`）按要求明文保存，请限制该文件权限；网页「访问设置」页的 Key 列表只显示掩码，点「显示」才单独请求一次明文，明文不写日志、不写浏览器存储；网页配置预览隐藏 Key，管理员明确确认编辑警告后才在编辑器显示真实 Key。不要分享编辑器截图或在公共设备上编辑，完整配置只保留在当前页面内存中，不进入审计日志。
- `/admin/probe` 仅接受回环来源调用。
- 不再需要某账号授权时，删除对应凭据文件并在 CodeBuddy 控制台撤销授权。

---

## 从源码构建

需要 `go.mod` 声明的 **Go 1.26.5 或更新工具链**：

```bash
git clone https://github.com/CangShui/workbuddy-gateway.git
cd workbuddy-gateway

go vet ./...
go test ./...

# 当前平台
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o workbuddy-gateway .

# 交叉编译示例
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/workbuddy-gateway-linux-amd64 .
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/workbuddy-gateway-windows-amd64.exe .
```

独立网页和构建脚本回归已集中到 `tests/`：

```powershell
.\scripts\test.ps1
```

Go 同包测试统一使用 `snake_case_test.go` 命名，仍位于源码包目录，不参与生产构建。完整目录说明见 [project-layout.md](project-layout.md)，测试命令见 [tests/README.md](../tests/README.md)。

PowerShell 一键构建：

```powershell
.\build.ps1                         # 检查并构建全部 9 个目标
.\build.ps1 -Only windows           # Windows x86、x64、ARM64
.\build.ps1 -Only linux             # Linux x86、x64、ARMv7、ARM64
.\build.ps1 -Only linux -Architecture arm -ArmVersion 6
```

| 系统 | 架构 | 产物 |
|---|---|---|
| Windows | x86 32 位 / `386`（需要 SSE2） | `workbuddy-gateway-windows-386.exe` |
| Windows | x86-64 / `amd64` | `workbuddy-gateway-windows-amd64.exe` |
| Windows | ARM64 | `workbuddy-gateway-windows-arm64.exe` |
| Linux | x86 32 位 / `386`（需要 SSE2） | `workbuddy-gateway-linux-386` |
| Linux | x86-64 / `amd64` | `workbuddy-gateway-linux-amd64` |
| Linux | ARM 32 位（默认 ARMv7） | `workbuddy-gateway-linux-armv7` |
| Linux | ARM64 | `workbuddy-gateway-linux-arm64` |
| macOS | x86-64 / `amd64` | `workbuddy-gateway-darwin-amd64` |
| macOS | ARM64 | `workbuddy-gateway-darwin-arm64` |

- **Windows ARM32 不受当前 Go 工具链支持**，不能用 ARM64 文件替代。Linux ARM32 可用 `-ArmVersion 5/6/7` 选择，文件名与最低 ARM 版本一致。
- 默认先运行 `go vet`、`go test`；不受调用者遗留的 `GOOS` / `GOARCH` 影响。各目标使用 `CGO_ENABLED=0`，x64 基线为 `GOAMD64=v1`、ARM64 基线为 `GOARM64=v8.0`。成功或失败后恢复原构建环境和工作目录。
- 默认输出到 `dist/`，同时生成 `SHA256SUMS`、`build-manifest.json` 与空密钥的 `config.example.json`；校验和覆盖二进制、清单与示例配置。
- `-OutputDir` 必须是项目内的独立子目录；`-Clean` 仅清理已知构建文件，不递归删除目录、配置凭据或其他文件。构建日志写入 `logs/build-YYYY-MM-DD.jsonl`。

---

## 免责声明

本项目仅用于个人学习与技术研究。腾讯 CodeBuddy（含国内站与国际站 workbuddy.ai）的接口协议与风控策略可能随时变化；请遵守腾讯服务条款，自行承担使用风险。本仓库不包含任何官方未公开的密钥或凭据。
