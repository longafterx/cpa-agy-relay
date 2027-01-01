# AgyRelay 使用参考

[中文首页](../README.zh-CN.md) · [图文安装](setup.zh-CN.md) · [English](reference.md)

> 从 AgyRelay [v0.12.0](https://github.com/longafterx/cpa-agy-relay/tree/v0.12.0) 起，多个工具会话可以共用一个推理进程。你还可以设置进程回收前的会话次数，并将额度刷新限制在管理端。

客户端可以沿用 CPA 的 `/v1/chat/completions`、`/v1/responses` 或 `/v1/messages` 接口。CPA 将 Responses 请求直接交给插件，并用内置转换器接入 Chat Completions、Claude Messages 和 Gemini 客户端。插件向 CPA 声明 `responses` 和 `codex` 两个格式名，共用一套 Responses 编解码。

插件保留输入项的顺序、指令、助手消息的 `phase`、函数和自定义工具、命名空间及客户端工具搜索。回传结果时沿用原来的 `call_id`。流式响应成功以 `response.completed` 结束，agy 报告达到 token 上限时以 `response.incomplete` 结束。

续聊可以传完整历史或插件签发的 `conversation_id`。插件支持前台无状态生成。Codex 可以在每次请求里附带可选的 OpenAI 托管 `web_search`。插件会跳过这项声明，保留可用的客户端工具。如果请求强制使用托管网页搜索，插件返回 HTTP 400。`previous_response_id`、仅含加密内容的推理历史及托管的 `file_search` 也会返回请求错误。指定 JSON 输出格式时，插件会提示 agy 并校验结果。指定输出 token 上限时，插件会提示 agy 并检查返回的用量。这两种情况下流式文本可能要等到本轮结束才发出。

模型请求统一通过 ACP（Agent Client Protocol）发送。同账号的普通问答、原生工具调用和模型发现共用常驻的 `agy acp` 进程，长提示词在同一个会话中分段发送。默认通过 MCP 提供客户端工具，大目录也保留原生调用。客户端负责每一项的授权和执行。

从 seed 插件迁移时，使用新配置键 `cpa-agy-relay`，并为 AgyRelay 分配独立的账号目录。容器内新账号默认写入 `/agy-relay/accounts`，原生部署默认写入 `~/.agy-relay-accounts`。切换客户端的模型前缀后请新建对话，原插件的 MCP 调用和会话签名密钥仍属于原插件。

## 发送请求

沿用 CPA 的 API 密钥和服务地址。将 `YOUR_CLIPROXY_API_KEY` 替换成自己的密钥。`agy-relay/default` 使用当前登录账号的 CLI 默认模型。

```bash
curl http://127.0.0.1:8317/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer YOUR_CLIPROXY_API_KEY' \
  -d '{
    "model": "agy-relay/default",
    "messages": [{"role": "user", "content": "用一段话说明这个仓库的用途。"}]
  }'
```

流式请求使用标准 Chat Completions 字段。如果要在流结束时获取用量信息，开启 `include_usage`。

```json
{
  "model": "agy-relay/default",
  "stream": true,
  "stream_options": {"include_usage": true},
  "messages": [{"role": "user", "content": "写一个简短的 Go 示例。"}]
}
```

### 图片和其他附件

发送图片时使用 OpenAI 格式的 `image_url` 内容块。下面的 Base64 数据是一张 1×1 像素的 PNG，可以替换为实际图片。

```json
{
  "role": "user",
  "content": [
    {"type": "text", "text": "这张图片的尺寸是多少？"},
    {
      "type": "image_url",
      "image_url": {"url": "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGNgYGAAAAAEAAH2FzhVAAAAAElFTkSuQmCC"}
    }
  ]
}
```

图片通过 ACP 的 `image` 内容块交给 `agy`。在 Responses 请求中，PDF 使用 `input_file`（`filename` 和 `file_data`），视频使用 `input_video`（`video_url`），两者都可以传 Base64 数据 URL。音频使用 `input_audio`，在 `input_audio.data` 中传纯 Base64，在 `input_audio.format` 中指定格式。

插件根据当前 `agy` 声明的能力选择发送方式。支持 `audio` 时直接发送音频，支持 `embeddedContext` 时把文档和视频作为 `resource` 嵌入。缺少对应能力时会回退到本地文件链接 `resource_link`，部分模型无法读取这种链接。

音频、视频和文档的单个文件解码后最多 100 MiB。每次提示词内嵌的这些附件合计最多 256 MiB，重复引用按次数累计。插件在发送第一段文本前校验内嵌附件。模型和网关可能有更低的限制。

### 客户端工具调用

Cline、RooCode、Cursor 等客户端可以通过 OpenAI 的 `tools` 数组声明函数。以下响应表示模型请求调用客户端的 `get_weather` 函数。

```json
{
  "choices": [{
    "finish_reason": "tool_calls",
    "message": {
      "role": "assistant",
      "tool_calls": [{
        "id": "call_12345_0",
        "type": "function",
        "function": {
          "name": "get_weather",
          "arguments": "{\"location\":\"Paris\"}"
        }
      }]
    }
  }]
}
```

客户端执行 `get_weather` 后，在下一次 Chat Completions 请求里附上工具结果，使用 `role: "tool"`，并将 `tool_call_id` 设为对应的调用 ID。工具目录的传输规则见[通过 MCP 提供客户端工具](#通过-mcp-提供客户端工具)。

### 继续会话

客户端可以照常发送完整的 `messages` 历史。插件按聊天记录指纹查找当前账号下匹配的 ACP 会话，命中时复用。

如需续接 `agy` 原生会话，可以保存 `/v1/chat/completions` 的 JSON 响应或最后一个流式分片中的 `conversation_id`。下一轮通过请求体中的 `conversation_id` 或请求头 `X-AGY-Conversation-ID` 传回该值。插件会使用原账号，只向 `agy` 发送本轮新增内容。进程重启后，插件根据当前 CLI 声明的能力调用 `session/resume` 或 `session/load` 恢复会话。若旧 ID 无法恢复，可省略 ID 并发送聊天历史以新建会话。

```bash
curl http://127.0.0.1:8317/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer YOUR_CLIPROXY_API_KEY' \
  -d '{
    "model": "agy-relay/default",
    "conversation_id": "YOUR_PREVIOUS_CONVERSATION_ID",
    "messages": [{"role": "user", "content": "把上一条回答概括成三点。"}]
  }'
```

原账号停用或额度耗尽后，该 ID 仍绑定原账号。旧版未签名的原生会话 ID 可用于直接登录到默认 `HOME` 的账号。迁移到托管账号时，省略旧 ID 并发送一次聊天历史，即可获得绑定新账号的 ID。

#### 换一个账号继续

同时传入已保存的会话 ID 和 `X-AGY-Continue-On-Another-Account: true`，并附上聊天历史，或提供 `agy_replay_summary` 和最新一轮消息。

```bash
curl http://127.0.0.1:8317/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer YOUR_CLIPROXY_API_KEY' \
  -H 'X-AGY-Continue-On-Another-Account: true' \
  -d '{
    "model": "agy-relay/default",
    "conversation_id": "YOUR_PREVIOUS_CONVERSATION_ID",
    "agy_replay_summary": "我们比较了两种设计，决定采用较简单的方案。",
    "messages": [{"role": "user", "content": "第一步该实现什么？"}]
  }'
```

插件在另一个符合条件的账号上新建原生会话，用请求中提供的历史或摘要恢复上下文。文件、设置和原生会话状态保留在原账号。请保存响应返回的**新 `conversation_id`**，后续请求省略换账号的请求头。如果没有其他可用账号，请求会失败。客户端可以用这个接口实现会话切换，管理面板只提供账号管理功能。

插件使用 `data_dir/config/conversation.key` 为账号绑定的会话 ID 签名。未设置数据目录的原生部署继续使用用户配置目录下的 `cpa-agy-relay/conversation.key`。重装或迁移时，要继续使用既有 ID，需要同时保留该文件和原账号的主目录。CPA 同时只启用一个调度器插件，原生会话续接和跨账号切换需要启用 AgyRelay 的调度器才能可靠地选择账号。

### 推理强度

可选值为 `low`、`medium`、`high`、`xhigh` 和 `max`，实际可用等级由模型决定。多个位置同时指定强度时，插件优先采用下列靠前的设置。

1. CPA 的括号后缀，例如 `agy-relay/gemini-4-hydrogen(xhigh)`。
2. 冒号后缀，例如 `agy-relay/default:xhigh` 或 `agy-relay/gemini-3.8-flash:high`。
3. 模型名自带的等级后缀，例如 `agy-relay/gemini-3.8-flash-medium`。插件会解析出基础模型和强度。
4. 请求体中的 `reasoning_effort`。在客户端有单独的强度选择器时，可以选基础模型名并通过该字段指定等级。
5. 请求头 `X-AGY-Effort` 或 `X-Reasoning-Effort`，其次是请求元数据中的 `reasoning_effort` 或 `effort`。
6. 插件配置中的 `reasoning_effort`，最后才是模型默认值。支持强度设置的 Gemini 默认 `high`，GPT-OSS 默认 `medium`。Claude 等不支持此设置的模型会使用基础模型。

## 配置项

除管理面板外，也可以通过 CPA 的 `config.yaml` 配置插件。下面是[容器部署](setup.zh-CN.md#docker)的示例。保留默认的 `binary_path` 即可在账号页安装 CLI。

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cpa-agy-relay:
      enabled: true
      binary_path: "agy"
```

所有字段都位于 `plugins.configs.cpa-agy-relay` 下。下表中的「空」表示可以省略该项。

| 字段 | 默认值 | 用途 |
| --- | --- | --- |
| `binary_path` | `agy` | 默认查找系统安装和托管入口。自定义路径优先，即使路径不存在也不会被自动替换。 |
| `data_dir` | 空 | 容器默认 `/agy-relay`。可指定独立的绝对目录，存放托管 CLI、新账号、签名密钥和模型缓存。请放在 CPA 的 `auth-dir` 之外。 |
| `use_cpa_proxy` | `false` | 所有账号的服务端请求使用 [CPA 的代理](#使用-cpa-代理)。开启后须提供有效的 CPA 代理 URL。 |
| `workdir` | 空 | 用于媒体处理与区分会话。ACP 进程和会话使用专用临时目录。 |
| `acp_max_processes` | `1` | 单个插件实例在所有账号上同时启动的 `agy acp` 进程上限，须为正整数。 |
| `acp_recycle_after_sessions` | `64` | 每个进程成功新建或恢复会话达到该次数后，等待已接收的请求完成再退出。须为非负整数。`0` 关闭按次数回收。 |
| `acp_idle_timeout` | `5m` | 进程连续空闲多久后退出，须为正时长。等待工具结果期间仍算忙碌。 |
| `acp_process_wait_timeout` | `5s` | 获取进程名额的最长等待时间，须为正时长。超时返回 HTTP 503，消息以 `acp_busy` 开头。 |
| `acp_tool_transport` | `mcp` | 默认按目录大小分三级处理，调用均走原生 MCP。显式选择 `prompt` 可使用隔离的文本工具协议。 |
| `mcp_batch` | `false` | 开启后，只有客户端显式允许并行时，才提供每批最多 8 项的批量调用。 |
| `mcp_result_timeout` | `5m` | 原生 MCP 等待单次或整批工具结果的时长。须为正时长，例如 `180s`，且受 `request_timeout` 剩余时间限制。 |
| `mcp_max_concurrent` | `4` | 单个插件进程内所有账号合计可保留的原生 MCP 活跃链数，须为正整数。 |
| `mcp_max_concurrent_per_account` | `0` | 按实际 AGY HOME 设置原生 MCP 活跃链上限。须为非负整数，`0` 表示只受全局上限约束。 |
| `request_timeout` | `30m` | ACP 单轮请求或整条 MCP 调用链的时间预算，须为正时长。 |
| `reasoning_effort` | 空 | 未在请求中指定时采用的推理强度。 |
| `dangerously_skip_permissions` | `false` | 兼容旧配置。转发的 ACP 请求始终关闭自动授权。 |
| `sandbox` | `false` | 对支持该参数的 CLI 传入 `--sandbox`。 |
| `limits_tracking` | `true` | 通过官方 CLI 查询账号额度，支持 agy 1.1.11 及以上版本，查询不消耗模型 token。 |
| `limits_management_only` | `false` | 设为 `true` 后，聊天只读取有效的额度缓存。管理页与额度接口仍可刷新，每个插件实例同一时间只查询一个账号。不能同时开启 `enforce_limits`。 |
| `limits_refresh_interval` | `1m` | 普通读取的缓存与失败重试间隔，最短 `10s`。额度窗口到期或模型请求触发额度错误后，下次读取会提前刷新。 |
| `enforce_limits` | `false` | 已知模型所在分组额度耗尽时，直接返回可重试的 HTTP 429（`agy_quota_exhausted`），省去启动 `agy` 的开销。部分付费方案可在额度用完后继续使用 AI 点数，因此默认关闭。 |
| `max_prompt_bytes` | `150000` | 提示词超过该字节数时按 `max_prompt_action` 处理。设为 `0` 会关闭分段，放入上下文的工具说明仍需完整容纳在一段中。 |
| `max_prompt_action` | `split` | `split` 接受长提示词，`error` 对超过字节上限的请求返回 HTTP 413。上限非零时，两者都会对超过 112 KiB 的已接受文本分段。 |
| `stream_keepalive_interval` | `15s` | `agy` 开始处理一轮请求后，等待期间按此间隔发送内容为 `""` 的流式增量，避免客户端或反向代理空闲超时。最短 `15s`，`0s` 关闭。 |
| `conv_debug_file` | 空 | 记录 ACP 会话指纹查找与保存过程的 JSONL 文件路径。日志含消息片段，建议只在短时排障时开启。 |
| `accounts_dir` | 空 | 每个账号各占一个子目录。优先使用显式设置。否则新账号写入 `data_dir/accounts`，未设置数据目录的原生部署使用 `~/.agy-relay-accounts`。请放在 CPA 的 `auth-dir` 之外。详见[多账号管理](#多账号管理)。 |

### 插件协议与回退

默认动态库同时导出 `cliproxy_plugin_init` 和 `cliproxy_plugin_init_v2`。CPA 加载时选择入口。插件无需查询 CPA 版本，切换协议也无需迁移账号、修改代理设置或重新登录。

| CPA | 双入口包使用的原生 ABI | 账号页 |
|---|---|---|
| v8.1.28 | v1 | 提示升级 CPA |
| v8.1.29 | v1 | 使用 v8 管理接口 |
| v8.1.30 起支持 v2 的加载器 | 优先 v2 | 使用同一套 v8 管理接口 |

Windows 使用 v2 时建议将 CPA 升至 v8.1.31 或更高版本，以包含原生桥接修复。定制构建以实际加载器为准。账号页的 CLI 信息会显示当前 ABI。受保护的 `GET runtime` 返回 `plugin_abi` 和 `plugin_schema`，两个入口都注册 Schema 6。管理接口版本独立于原生 ABI。

支持 v2 的 CPA 仅在找不到 v2 入口时查找 v1。v2 初始化或注册失败时，本次加载失败。插件不会切换协议重放登录、模型请求或工具调用。热替换失败后，CPA 可以重新配置仍在内存的原实例以恢复服务。请移走失败的候选文件，避免下一次加载再次选中它。

**回退到纯 v1**　先停止分配新请求并等在途对话结束。核验[备用包](setup.zh-CN.md#从源码构建)的 SHA-256，停止该 CPA 节点，用同平台纯 v1 动态库替换当前文件。保留配置、`auth-dir` 和 `/agy-relay`。不要将两份同 ID 的库长期放在扫描目录。重启 CPA 后刷新账号页，确认显示 `ABI v1 · Schema 6`，再验证一条普通请求和一次流式续聊。同路径覆盖文件后，仅保存插件设置可能仍在使用内存中的旧库。

### CPA v8 管理接口

账号页需要 **CPA v8.1.29 或更高版本**。页面先通过 `GET /v8/management/plugins` 查找 `cpa-agy-relay`，再请求 `/v8/management/plugin-routes/cpa-agy-relay/agy-relay/` 下的接口。每次调用都将 `runtime_generation` 放入 `X-CPA-Plugin-Generation` 请求头。如果 CPA 返回了 `artifact_sha256`，页面还会携带 `X-CPA-Plugin-SHA256`。CPA 在调用插件前会校验这些信息。

| 方法 | 上述前缀下的路径 | 用途 |
|---|---|---|
| GET | `accounts` | 读取账号和各账号的额度。加 `?refresh=1` 立即刷新。 |
| GET | `limits` | 读取额度。加 `?refresh=1` 立即刷新。 |
| GET | `proxy` | 读取当前生效的代理状态。 |
| GET、POST | `runtime` | 读取本地 CLI 状态或发起操作。 |

脚本调用时，将 CPA 管理密钥放入环境变量 `CPA_MANAGEMENT_KEY`。下面用 `curl` 和 `jq` 读取 CLI 状态，示例携带必需的运行代次请求头。

```bash
base=http://127.0.0.1:8317/v8/management
generation=$(curl -fsS -H "Authorization: Bearer $CPA_MANAGEMENT_KEY" "$base/plugins" |
  jq -er '.plugins[] | select(.id == "cpa-agy-relay" and .effective_enabled and (.fused != true)) | .runtime_generation // empty') &&
curl -fsS -H "Authorization: Bearer $CPA_MANAGEMENT_KEY" \
  -H "X-CPA-Plugin-Generation: $generation" \
  "$base/plugin-routes/cpa-agy-relay/agy-relay/runtime"
```

如果 CPA 返回 HTTP 409 且错误码为 `plugin_generation_mismatch` 或 `plugin_artifact_mismatch`，请重新获取插件列表。账号页会自动重试一次读取请求。对于 CLI 操作，页面会刷新状态，由你核对后决定是否再次提交。错误码 `busy` 表示已有其他 CLI 操作正在进行。

### 管理 CLI 版本

打开 **AgyRelay accounts**，查看平台、来源、路径和已安装版本。打开页面只读取本地版本。若 `binary_path` 保留为 `agy`，插件会先查找 `PATH` 和常用安装目录，找不到时使用托管入口。手动安装的 CLI 只提供版本检查。原生部署未设置 `data_dir` 时，托管 CLI 位于 `~/.agy-relay/bin/agy`，原有账号、密钥和缓存的位置不变。

- **安装 agy** 从 Google 官方 HTTPS 发布清单下载当前版本，检查 SHA-512，在临时 HOME 中验证 `agy --version`。失败时原 CLI 继续可用。
- **检查更新** 只获取版本信息。发现新版本后可选择在线更新。**重新安装** 会重新下载官方最新版。托管 CLI 使用 `AGY_CLI_DISABLE_AUTO_UPDATE=true`，手动安装保留原更新方式。
- **本地切回** 会再次校验上一个托管版本的文件和版本号，无需下载。回退只切换程序，无法撤销上游 CLI 对账号数据的更改。操作前请备份，并避开正在处理的请求和登录。
- 使用 [v8 插件管理接口](#cpa-v8-管理接口) `/v8/management/plugin-routes/cpa-agy-relay/agy-relay/runtime`。`GET` 返回本地状态。`POST` 的 JSON 只接受 `action`，值可以为 `check`、`install`、`update`、`reinstall` 或 `rollback`。收到 HTTP 202 后，用 `GET` 查看 `running`、`phase`、`percent` 和 `error`。并发冲突返回 HTTP 409。

### 使用 CPA 代理

1. 在 CPA 的 **配置面板 → 网络配置** 设置代理 URL（`requests.proxy-url`）。支持 HTTP、HTTPS、SOCKS5 和 SOCKS5H。例如在能访问宿主机代理的 Docker Desktop 容器里，可以填 `socks5://host.docker.internal:7890`。容器里的 `127.0.0.1` 指向容器自身。
2. 在 **AgyRelay accounts** 打开 **使用 CPA 代理**，或在 **插件 → 已安装 → AgyRelay → 编辑配置** 启用 `use_cpa_proxy` 并保存。两个入口修改同一项，影响所有账号。开关默认关闭，此时 `agy` 继承 CPA 进程的环境变量，CLI 检查和下载遵循系统 HTTP 代理环境变量，远程附件沿用原来的直连方式。
3. 确认账号页显示预期的协议和地址，再添加账号或刷新额度。「已配置」只表示插件收到了格式有效的地址，实际连通性取决于 CPA 所在机器或容器。

开启后，CLI 版本检查与安装包下载、服务端的 Google 授权码交换、由 `agy` 执行的令牌刷新、模型发现、推理、额度查询和远程附件下载使用代理。CPA 为单次 OAuth 登录指定的代理仅用于该次登录。浏览器中的授权页面、客户端执行的工具和本地 MCP 回环通信不受此开关影响。下载附件时，插件仍在服务端解析域名并检查每一跳的所有 IP，拒绝内网目标。

等待 CPA 下发配置、代理地址为空或无效时，插件暂停外网请求。代理连接失败时不会自动改为直连。修改开关或切换代理地址会回收旧的 `agy` 进程，可能中断正在进行的请求。尚未完成的登录需要重新发起。请仅使用可信代理，参阅[安全说明](../SECURITY.md#outbound-proxy)。

### ACP 如何发送长提示词

当 `max_prompt_bytes` 非零时，通过长度检查且超过 **112 KiB** 的文本会按 UTF-8 字符边界分段。插件按顺序向**同一个 `agy` 会话**发送各段。每发出一个中间段就取消该次生成，等待这一段处理结束，再发送下一段。最后一段才携带媒体附件，并把回答返回给客户端。本轮提示词中实际发送的工具定义也计入文本预算。

分段依赖 `agy` 1.5.17 及以上版本保留已收到的文本。需要分段时，旧版本或无法识别的版本返回 HTTP 413。若配置 `max_prompt_action: error`，超过 `max_prompt_bytes` 的请求会在分段前被拒绝。若配置 `max_prompt_bytes: 0`，带工具定义或原生工具补充说明的提示词超过 112 KiB 时返回 HTTP 413，其他超长文本仍可能被 CLI 截断。

插件通过 CPA 的 `usage_measurements` 上报本次提示词的分段情况。普通提示词算一段。原生 MCP 工具结果续传沿用原提示词，无需重复上报。指标不进入客户端响应，也不参与 token 计费。

| 指标 | 含义 |
| --- | --- |
| `acp.prompt_bytes` | 各段文本的 UTF-8 字节数之和，含续接标记，不含媒体附件。 |
| `acp.prompt_parts` | 已写入的中间段数，加上准备成功的最后一段。版本检查未通过时为 0。 |
| `acp.seed_ms` | 处理所有中间段的总耗时，含最后的 150 毫秒保护等待，不含最终回答生成时间。 |
| `acp.seed_cancel_count` | 处理各中间段时尝试发送 `session/cancel` 的次数，含重试。中间段提前结束时可以为 0。 |
| `acp.seed_failures` | 分段准备或中间段发送失败的次数，含版本不支持和处理中断。 |

分段失败时，插件会记录不含提示词的计数日志。流式请求还可通过关闭事件返回指标。非流式错误响应没有指标字段，排查时请查看插件日志。分段前触发的 `max_prompt_action: error` 不计入分段失败。

## 用量与额度

Antigravity 按模型分组跟踪额度，例如 *Gemini Models* 和 *Claude and GPT models*。每组可包含每周额度和 5 小时额度。启用 `limits_tracking` 后，可以从管理接口和模型请求的响应头查看额度。agy 1.5.22 及以上使用 `agy usage --json`，1.1.11 至 1.5.21 使用固定的内置命令 `agy -p /usage --output-format json`。两者返回相同格式的额度报告，聊天请求始终使用 ACP。

- **管理 API**　携带 [v8 管理请求头](#cpa-v8-管理接口) 调用 `GET /v8/management/plugin-routes/cpa-agy-relay/agy-relay/limits`。加上 `?refresh=1` 可跳过缓存，立即查询。返回结构见下例。
- **模型请求的响应头**　`X-AGY-Limit-Group` 指明模型分组。`X-AGY-Limit-Weekly-Remaining`、`X-AGY-Limit-Weekly-Reset`、`X-AGY-Limit-5h-Remaining` 和 `X-AGY-Limit-5h-Reset` 提供剩余额度和重置时间。要让客户端收到这些头，需设置 `requests.passthrough-headers: true`，旧版配置使用顶层的 `passthrough-headers: true`。
- **CPA 额度 API**　携带 CPA 管理密钥调用 `GET /v8/management/plugins/cpa-agy-relay/quota?auth_index=<index>`，通过 `quota.fetch` 查询指定 `agy-relay` 凭据的额度。此 CPA 接口无需插件运行代次请求头。

```json
{
  "provider": "agy-relay",
  "tracking": true,
  "fetched_at": "2026-11-15T14:20:00Z",
  "groups": [{
    "name": "Gemini Models",
    "description": "Models within this group: Gemini 3.8 Flash",
    "buckets": [
      {"id": "gemini-weekly", "window": "weekly", "remaining_fraction": 0.93, "reset_time": "2026-11-21T06:20:27Z"},
      {"id": "gemini-5h", "window": "5h", "remaining_fraction": 1, "reset_time": "2026-11-15T19:16:01Z"}
    ]
  }]
}
```

CPA 额度页加载和手动刷新都会调用 `quota.fetch`。插件每次都主动查询，失败时向 CPA 返回错误。AgyRelay 账号页会标明刷新失败和上次成功查询时间，只显示尚未过期的历史额度。已过期的窗口显示“已过期，额度未知”。

读取插件的 `/limits` 和 `/accounts` 接口时，即使 HTTP 状态为 200，也要检查报告或各账号的 `error` 字段。查询失败时，`fetched_at` 保留上次成功时间，已过期窗口的 `remaining_fraction` 为 `null`。没有历史数据时，`/limits` 返回 HTTP 502。

内存较小的机器可同时设置 `limits_tracking: true` 和 `limits_management_only: true`。聊天不会为查询额度启动辅助进程。缓存为空、过期或查询失败时，聊天响应省略额度头。打开账号页或请求额度接口仍可能在推理进程之外依次运行 `agy --version` 和额度命令。多账号刷新排队执行，每个账号的 45 秒时限包含排队时间。配置更改或插件退出会取消旧的额度查询。

同一账号的并发查询共用一次 CLI 调用。默认情况下，聊天请求在后台刷新额度，查询失败后暂停发送额度响应头。开启 `enforce_limits` 时，已知耗尽且尚未重置的窗口仍会限制请求。

模型请求遇到 `agy` 额度错误时，插件将其转换为 HTTP 429，并保留 Antigravity 报告的 `retryable`，供 CPA 判断是否冷却账号或重试。`enforce_limits` 拒绝请求时还会提供 `retry_after_seconds`，CPA 可将其转换为 `Retry-After` 响应头。

无效请求体使用 `request_scoped`（HTTP 400），不会让账号进入冷却。只有当新建的 ACP 会话返回了非空模型列表、其中没有目标模型及其推理强度变体，且 `agy` 明确拒绝选用该模型时，插件才返回 `model_not_found`（HTTP 404）。

如果模型列表为空、加载失败，或列表中有该模型但选模时提示不存在，插件会在发送任何提示词、分段内容或工具结果前重建一次新会话。再次失败时返回 `agy_model_discovery_failed`（HTTP 503），并通过 `retry_after_seconds: 5` 建议 CPA 在 5 秒后重试。显式指定会话 ID 时，插件不会为此另开对话。

原生 MCP 还会等待 `tools/list` 成功写回，之后才开始流式保活和发送提示词。等待 20 秒超时时沿用上述重试规则，持续超时返回 `agy_mcp_catalog_unavailable`（HTTP 503）。当请求提供客户端工具时，即使选模成功，插件也会检查当前 AGY 进程的启动日志。若出现 `Failed to poll FetchAvailableModels`，按模型目录加载失败处理。此时 AGY 可能仍列出模型，却未向模型提供客户端工具。每个常驻进程检查一次启动日志，进程退出后清理专用目录和日志。ACP 协议没有提供模型最终收到的工具清单。

## 多账号管理

`agy` 把登录状态、设置和会话保存在 `$HOME/.gemini/antigravity-cli` 中。多个账号需要各自独立的主目录。CPA 选定账号后，插件使用该账号的 `HOME` 启动 `agy`。Windows 上还会设置 `USERPROFILE`。

**不要将 `accounts_dir` 设为 CPA 的 `auth-dir` 或其子目录。** CPA 会递归扫描其中的 JSON 文件，可能把 `agy` 的内部文件识别为 OAuth 账号，导致面板多出 `module` 或 `Unknown` 条目。AgyRelay 检测到目录冲突时只记录警告，不会自动移动文件。

[Docker 部署](setup.zh-CN.md#docker)时，保留 CPA 的 `auth-dir` 挂载，再单独挂载 `/agy-relay`。更改 `data_dir` 或 `accounts_dir` 只影响新账号的位置，已有账号继续使用注册文件中的 `home`。若需要迁移，先停止 CPA，备份两处数据并复制完整的账号目录（含隐藏文件），更新受影响的 `agy-relay-*.json` 中的 `home` 及显式设置的 `accounts_dir`，再启动 CPA。更改账号主目录路径会改变会话绑定，旧会话可能需要携带历史重新发起。

### 在管理面板中添加账号

1. 在与 CPA 同源的管理面板勾选「记住密码」并登录，打开侧栏的 **AgyRelay accounts**。账号页读取该站点保存的管理登录信息，兼容 CPAMC 的 `enc::v2::` 及旧版存储格式。
2. 点击「添加账号」，然后点击「打开 Google 登录页」，或复制链接到其他浏览器配置文件，用目标账号登录。
3. 将 Google 显示的授权码粘贴回账号页并点击「添加」。登录成功后就可以看到账号状态、模型分组和剩余额度。

账号页跟随同源 CPA 面板的语言设置。面板选用简体或繁体中文时，账号页显示简体中文，其他语言显示英文。分享屏幕前可以启用「隐藏邮箱地址」，页面会用编号代替账号名，同时隐藏凭据文件名和主目录。该偏好保存在当前浏览器，仅影响页面显示。

管理面板的 OAuth 登录页也有 **AgyRelay** 入口。该入口需要粘贴完整的 `antigravity.google/oauth-callback` 回调 URL。侧栏账号页可以直接粘贴授权码。

面板添加账号支持 Linux 和 macOS。插件在 `accounts_dir` 下创建新主目录并启动官方 CLI 登录，把用户粘贴的授权码交给 `agy`。令牌由 `agy` 自行交换和保存，CPA 的凭据文件只需指向该账号的主目录。

### 手动添加账号

先为每个账号创建主目录，分别运行 `agy` 完成登录并退出。

```bash
mkdir -p ~/.agy-relay-accounts/work ~/.agy-relay-accounts/personal
HOME=~/.agy-relay-accounts/work agy
HOME=~/.agy-relay-accounts/personal agy
```

将现有插件配置的 `accounts_dir` 指向这两个主目录的上级目录。

```yaml
plugins:
  configs:
    cpa-agy-relay:
      accounts_dir: "~/.agy-relay-accounts"
```

插件注册或重新配置时，会扫描 `accounts_dir` 下已登录的主目录，并为首次导入的账号在 CPA 的 `auth-dir` 中生成 `agy-relay-<email>.json`。也可以手动创建相同格式的凭据文件。如果没有 `home` 字段，插件将使用 CPA 进程自身的 `HOME`。

```json
{
  "type": "agy-relay",
  "email": "work@example.com",
  "label": "work@example.com",
  "home": "/home/me/.agy-relay-accounts/work",
  "disabled": false
}
```

### 账号路由、停用和移除

- 新对话遵循 CPA 的 `routing.strategy`。默认的 `round-robin` 在同一优先级的可用账号间轮询，`fill-first` 优先使用第一个可用账号。在支持 `weighted-round-robin` 的 CPA 上，可以为凭据文件设置数字 `weight`。例如权重 `3` 和 `1` 对应大约 75% 和 25% 的请求数，实际 token 消耗取决于各次请求。各账号单独计算额度。
- 已有原生会话默认使用原账号。客户端可以显式携带历史或摘要换账号继续。[继续会话](#继续会话)
- **停用**会使账号退出轮询，并撤销该账号的模型注册，登录状态仍保留。所有 `agy-relay` 账号都停用后，CPA 将不再注册 `agy-relay/` 模型。要整体停止提供服务，可以停用插件。
- **移除**会删除 CPA 凭据文件，保留 `agy` 账号主目录和登录状态。插件在签发过凭据的主目录中写入 `.cpa-agy-relay-auth-file-issued` 标记，防止重新加载时自动导入已移除的账号。需要重新导入时，可以删除该标记。
- 插件通过每个启用账号的 ACP 会话查询可用模型。上游查询失败时可以调用 `agy models`。首次注册没有缓存的账号时，模型发现会等待进程名额，最多等待 `acp_process_wait_timeout`。若已有缓存，进程繁忙时优先使用缓存。名额不足不会启动备用命令，也不会触发上游错误的退避计时。各账号独立保存 `agy` 设置和登录状态。

## 通过 MCP 提供客户端工具

原生 MCP 默认开启，已使用本地模拟模型在 `agy` 1.5.31 和 1.6.4 上验证。需要 CLI 支持 ACP 的 HTTP MCP、`session/close` 和会话元数据，构建时需要嵌入权限检查程序。握手缺少必要能力时，工具请求会在发送提示词前返回 HTTP 503（`request_scoped`）。如需始终通过提示词传递工具定义，可以在管理面板的 `acp_tool_transport` 字段选择 `prompt`，或使用以下 CPA 配置。

```yaml
plugins:
  configs:
    cpa-agy-relay:
      acp_tool_transport: prompt
```

使用 `prompt` 传输时，插件按本次请求的工具清单检查模型返回的调用。调用了清单以外的工具时，插件会在同一会话里请模型只用清单中的工具重发整批调用。工具调用 JSON 格式错误和工具名不在清单里共用每轮一次的纠正机会，纠正后仍有清单以外的工具，请求返回 HTTP 502（`request_scoped`）。

当 agy 声明支持 ACP `turnUsage` 时（已验证 agy 1.5.31），AgyRelay 在内存里保存本轮累计用量。每次原生 MCP 工具交接时，插件按差值上报输入、缓存读取、输出和推理 token。推理 token 已包含在输出中。一次生成调用多个工具时，只有首个工具响应记录这次用量。最终响应只记录剩余用量。中途取消会保留已返回的用量。

不支持 `turnUsage` 的旧版 agy 仍通过会话记录统计输入、缓存读取和输出。会话记录没有独立的推理计数，无法分步归属时，插件会省略推理明细。会话记录不可读时，以最终 ACP 回包结算。

### 怎样判断零用量

支持 `usage_measurements` 的 CPA 会在成功的原生 MCP 请求上收到以下三种标记之一。非流式请求通过执行结果上报指标。流式请求通过终帧的 `host.stream.emit` 回调上报，让 CPA 在结算用量前收到指标。如果未能交付终帧，插件通过 `host.stream.close` 上报已有的提示词指标。宿主会给指标名加上 `cpa-agy-relay:` 前缀。客户端的 Responses 正文和 SSE 事件不包含这些内部指标。

| 标记 | 含义 |
| --- | --- |
| `mcp.reported` | 有已确认的新增用量，也可能包含之前延迟到达的用量。 |
| `mcp.continuation` | 同一批工具继续交接，之前已上报该次生成，无需重复计费。 |
| `mcp.pending` | 通知缺失、异常或证据不足。后续有效累计值只补记尚未上报的差额。 |

对支持 `turnUsage` 的 CLI，插件用工具钩子的步骤号、调用 ID、工具名和 ACP 授权交叉核对。仅用量不变且有连续步骤等证据时，才判为同批续传。首个工具先于用量通知到达时最多等 40 毫秒。待确认状态下取消或超时会记录告警。进程退出后无法补记仍未确认的用量。插件不引入数据库，也不修改已返回的记录。

上游缺少 `thoughtTokens` 时，仍保留有效的输入、缓存和输出。无法从两次累计值确定本次推理用量时，响应省略推理明细，CPA 收到 `mcp.reasoning_unknown`。明确上报的零值仍保留。只展示 token 数的面板上，续传和待确认都可能显示为 0。

`mcp.builtin_denied` 记录被工具钩子拦截的非客户端工具次数。插件会提示模型选择当前会话注册的客户端函数。权限钩子只转发会话 ID、步骤号、调用 ID 和工具名，不传工具参数。耗时和告警日志不包含这些标识或对话内容。

| 毫秒指标 | 统计范围 |
| --- | --- |
| `mcp.prepare_ms` | 从插件接收请求到选定原生 MCP 路径。 |
| `mcp.resume_ms`、`mcp.write_ms` | 续传时解析并认领工具结果、写回本地 MCP 连接。没有写回时间戳时，这段时间计入等待。 |
| `mcp.wait_ms` | 等待下个工具或本轮结束，可能包含 CLI 启动、模型生成和流式文本发送。 |
| `mcp.emit_ms` | 从工具或最终结果到达开始，涵盖用量核对和响应组装。流式请求统计到发送终帧前。 |
| `mcp.first_frame_ms` | 从请求进入插件到 CPA 首次成功接收流式事件，可能是保活帧。此值和其他阶段有重叠。 |

### 大工具结果与上下文占用

AGY 1.5.31 会把超过 10,240 字节的工具文本转存为服务器文件。原生 MCP 在写回前按 UTF-8 字节检查合并后的文本，计入换行和批次标签。阈值内原样交付，超出时返回首尾预览和随机结果 ID。媒体单独传递。批次预览列出每个子结果的偏移量。

模型通过 `relay_read_result` 读取遗漏部分，提供 `result_id`、字节偏移 `offset` 和可选的 `limit`（4 至 8,192 字节）。读取下一页使用返回的 `next_offset`，直到 `eof=true`。若客户端已有同名工具，插件为分页工具另选名称。分页只读已交付的文本，不能读取路径、执行命令或代替客户端必选工具。

每条活跃链最多保留 8 MiB 结果文本，容量不足时先淘汰最早的结果。ID 在 5 分钟后或本轮结束时失效。单份结果超过上限会明确提示截断，无法分页。下列指标只发往支持 `usage_measurements` 的 CPA，不写入客户端正文。

| 指标 | 含义 |
| --- | --- |
| `mcp.result_bytes` | 单项或整批合并后的文本字节数。 |
| `mcp.result_paged`、`mcp.result_truncated` | 可分页和无法保留全文的结果次数。 |
| `mcp.result_evicted`、`mcp.result_page_reads`、`mcp.result_page_errors` | 因容量淘汰的结果数、成功读取次数和失败次数。 |
| `acp.context_used`、`acp.context_size` | AGY 最近一次有效上报的已用和总窗口 token 数。 |
| `acp.context_usage_bps` | 窗口占用率，7,500 表示 75%。压缩后可以下降，不计入账单，也不会触发自动压缩。 |
| `acp.history_reused` | 本次复用的历史消息数。 |

### 多工具交付

将下面两项写入插件配置即可启用批量交付。默认关闭 `mcp_batch`。客户端还需明确发送 `parallel_tool_calls: true`。指定单个工具、禁止并行或省略并行字段时，仅支持单项。依赖前一项结果的操作和工具发现应单独调用。

```yaml
plugins:
  configs:
    cpa-agy-relay:
      acp_tool_transport: mcp
      mcp_batch: true
```

模型选择 `relay_batch` 后，插件为每个子调用生成独立 ID。客户端逐项决定执行或拒绝，并在同一次请求中回传全部结果，顺序不限。插件按 ID 匹配，保留原始拒绝、失败和媒体内容。缺项、重复、未知 ID、跨账号、跨客户端及过期结果返回 HTTP 409。校验通过后一次性认领整批，超时、取消和交付时断流会清理整批。状态仅在内存中维护。

首个请求通过 `mcp.catalog_full`、`mcp.catalog_compact` 或 `mcp.catalog_wrapped` 记录目录级别。工具响应中，`mcp.batch_offered` 表示提供了批量能力，`mcp.batch_used` 表示实际交付至少两项，`mcp.batch_calls` 记录该批的子调用数。前两项的计数可计算工具响应中批量交付的占比。同一任务可能产生多次工具响应，按任务统计时需单独分组。

普通 MCP 调用仍由 `agy` 逐项交付，可能产生零用量续传。以下命令使用系统 Python 3、临时账号目录、测试密钥和本机模拟模型，验证 CLI 的交付顺序。

```sh
make mcp-relay
AGY_MCP_PROBE_BIN="$(command -v agy)" go test -tags 'mcp_embed mcp_probe' -run '^TestMCP(Batch|Page|Resident|Account)Delivery$' -count=1 -v -timeout 90s ./internal/agy
```

探测测试让模拟模型一次生成 7 个工具请求，暂留首个结果 1.2 秒。如果此时第二个调用已经到达，测试会提示重新评估批量交付能力。正常转发过程中没有这段等待。常驻进程探测会记录真实 CLI 的 PID，检查三个带工具会话、普通问答和模型发现共享同一进程，并验证取消其中一个会话后，其余会话和新问题仍能完成。

### 大目录的三级处理

先应用 `tool_choice` 和客户端延迟加载规则，再按包含分页入口的完整 MCP 工具列表序列化后的字节数选择路径。三级均按会话注册 MCP 工具，使用同一套权限检查。

1. **完整目录**不超过 54,000 字节时，直接注册原生 MCP 工具。
2. **精简目录**将顶层描述按工具名完整放入上下文。原生 MCP 保留工具名和参数结构，包括字段说明与枚举值。
3. **统一入口**用于精简后仍超限的目录。上下文携带完整工具定义，MCP 注册 `relay_call` 或允许批量时的 `relay_batch`。插件先校验全部工具名称和参数，再向客户端交付。外部 Schema 引用不会被加载。

前两级增加批量入口会超限或重名时，保留原工具并省略可选入口。第三级遇到重名会使用独立入口名。若上下文也无法完整交付则返回 HTTP 413。上下文中的工具定义仍占用模型输入。

客户端可通过 Responses 或 Chat Completions 接口带回结果。服务端保持原来的 `agy` 请求，收到结果后继续生成。
单项或整批共用一次 `mcp_result_timeout`，默认 **5 分钟**，涵盖客户端审批、执行和上下文压缩。整条链受 `request_timeout` 限制。若压缩后只剩摘要、原调用 ID 已丢失，插件无法恢复该调用，也不会猜测结果归属。目录变化时，重放需要提供匹配的原始历史及工具调用。
如果工具结果后面带有 Codex 的 `<command_sessions>` 开发者状态消息，插件会识别前面的原调用，校验账号、客户端、历史和完整批次，再沿用原名额和剩余超时时间新开逻辑会话。重放需要客户端提供原始历史与工具定义，工具结果和状态消息按原顺序传递。已过期、重复或归属不匹配的回传会收到 HTTP 409。

### 推理进程的生命周期

| 场景 | 默认行为 |
| --- | --- |
| 同账号同时打开 3 个带工具会话 | 合并冷启动，共用 1 个 `agy acp`，占用 3 个原生 MCP 名额。模型发现和普通问答也复用该进程。 |
| 同一轮调用多次工具 | 保留原 ACP 请求。每次回传按调用 ID 直接交给原会话，无需再申请进程。 |
| 本轮结束后继续提问 | 关闭本轮工具会话，注销临时入口和凭证。下轮可在同一进程中恢复历史、重新注册工具。 |
| 取消或工具等待超时 | 只清理对应会话。若 CLI 无法确认会话已关闭，进程停止接收新任务，等其余会话结束后退出。 |
| 切换到其他账号 | 当前进程空闲后先回收，再用新账号 HOME 启动。忙碌超过 `5s` 返回 HTTP 503（`request_scoped`，`acp_busy`），不冷却或轮换凭据。 |
| 累计新建或恢复会话达到 `64` 次 | 停止接收新会话。已接收的请求和工具续接可以完成，全部结束后回收进程。 |
| 没有正在执行或等待回传的请求 | 连续空闲 `5m` 后自动退出。其他账号需要名额时可以提前回收。 |

登录身份由 CLI 的 HOME 决定。不同 Google 登录需要独立目录。主机有足够内存且需要两个账号同时推理时，可以设置 `acp_max_processes: 2`。名额用完后优先回收最久未用的空闲进程。调低上限时先回收空闲进程。仍然超出上限时，新会话等待已有请求完成并释放名额，工具回传可以继续。进程从启动前占用名额，到操作系统确认退出后释放。

部分 CLI 在 `session/close` 之后仍持有目录监听资源。插件按成功的 `session/new`、`session/resume` 和 `session/load` 次数计数，包括模型发现临时打开的会话。直接回传工具结果不增加计数。已经获得名额的并发请求和需要新开会话的工具续接可能让计数略超阈值。旧进程退出后，下个请求按需启动新进程。

进程上限按插件实例计算。登录、额度查询、版本检测、备用模型列表命令和短时权限检查程序单独运行。进程复用后，每轮历史、图片和工具结果仍会占用内存。一个进程异常退出会中断其中所有活跃会话，并清理未完成的工具调用，插件不会自动重放已交付的客户端操作。

### 原生 MCP 并发与账号隔离

默认全局最多 **4 条**活跃链。多账号环境可将 `mcp_max_concurrent` 设为 `4`、`mcp_max_concurrent_per_account` 设为 `3`，让单个账号最多占用三个名额。凭据文件指向同一实际 HOME 时，共用登录状态和并发上限。默认 HOME、显式路径和符号链接都参与匹配。检测到多个启用的凭据共用 HOME 时，日志只显示数量和短指纹，插件保留原有凭据。需要独立登录时，请为每个账号配置独立目录。

新链在认领历史记录前申请名额，等待客户端执行期间仍占用名额，本轮结束后释放。原链续传及工具目录变化后的重放沿用原名额和截止时间。调低上限不会中止已在运行的链。计数只保存在当前插件进程的内存中。

启用单账号上限后，支持 `ExcludeCandidates` 的 CPA 可在新工具请求中跳过已满账号，按原策略选择其他可用凭据。绑定会话和待回传的工具仍由原账号处理。最终以执行时的并发检查为准。名额不足时返回 HTTP 503，错误码为 `request_scoped`，消息以 `mcp_busy` 开头。CPA 不因此重试其他凭据或冷却账号。等待名额释放后，可用原历史重试。

无显式会话 ID 时，插件在内存中保留最多 256 条可单次认领的会话引用、历史指纹和分页消息位置，有效期 30 分钟。账号、客户端凭据、模型、指令、工具、并行调用设置和历史全部匹配时，常驻进程恢复原 CLI 会话，只发送新增用户消息和当前指令。客户端仍需提交完整历史。插件从当次提交的文本重新生成分页 ID，不保留上一轮结果正文。历史变化、无法完整重建分页或旧会话消失时，插件会在发送提示词前改用完整历史。显式会话 ID 仍按指定会话处理。

## 工作目录与权限

每个常驻进程使用专用临时目录，并禁用默认自定义项。`workdir` 仍用于媒体处理与会话区分。客户端工具使用自己的项目目录。

插件只在 `127.0.0.1` 上监听一个临时 HTTP 端口。每轮工具会话通过 ACP 的 `mcpServers` 参数获得独立的随机服务名、路径、Bearer 凭证、工具白名单和分页句柄。客户端不能指定服务地址。钩子使用单独的进程凭证。工具执行前分别核对会话 ID、工具名和调用元数据。HTTP 凭证只用于本机工具通信，Google 登录由 CLI 管理。

插件保留旧版 `dangerously_skip_permissions` 字段，转发 ACP 请求时始终关闭自动授权。Prompt 路径通过 `PreToolUse` 拒绝本地工具，MCP 仅允许当前目录已注册的客户端入口。在分段输入、修复格式和复用进程时也检查钩子配置，缺失或变化就停止发送。保护依赖 CLI 正确执行钩子，部署时仍需限制服务账号的系统权限。详见[安全文档](../SECURITY.md)。

## 为什么使用官方 CLI

AgyRelay 通过官方 CLI 的 ACP 接口发送请求。Google 登录、账号会话、模型访问、权限检查以及与上游服务的通信均由 `agy` 管理，插件无需获取账号的会话令牌。

## 开发与测试

源码构建需要 Go 1.26.10 或更高版本、Make 和 C 编译器。用 `make package` 可以在 `dist/` 下生成 ZIP 安装包和 SHA-256 校验文件。发布工作流覆盖 Linux、macOS、Windows 的 amd64 和 arm64，账号页已在 Linux ARM64 上通过 CPA v8.1.29 和 v8.1.39 测试。

构建插件时，Go 会下载锁定版本的 CLIProxyAPI 官方 SDK（v8.1.39）、Protobuf 和 JSON Schema 校验库等依赖。在仓库根目录运行以下命令即可验证本地构建。

```bash
make test
make smoke
make smoke ABI=v1
```

`make test` 运行 Go 测试，包括 MCP 中继和跨两次客户端请求的工具调用往返。在 Linux 和 macOS 上，`make smoke` 分进程加载同一动态库的两个入口，`make smoke ABI=v1` 验证仅有旧入口的备用包。要单独验证账号页及其语言切换，可运行 `node --test scripts/accounts_page_test.mjs`。

## 贡献

欢迎提交 Issue 或 Pull Request。参与开发前请阅读贡献指南，报告安全问题请按安全文档中的流程进行。[贡献指南](../CONTRIBUTING.md) · [安全文档](../SECURITY.md)

## 许可证

本项目采用 MIT 许可证。[LICENSE](../LICENSE)
