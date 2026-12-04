# AgyRelay 使用参考

[返回图文安装指南](../README.zh-CN.md)

客户端可以沿用 CPA 的 `/v1/chat/completions`、`/v1/responses` 或 `/v1/messages` 接口。CPA 把请求转换成插件使用的 Chat Completions 格式，选择一个已启用的 `agy-relay` 账号，再由 `agy` 使用该账号向 Google 发起请求。

默认使用 ACP（Agent Client Protocol）。普通请求可以复用常驻的 `agy acp` 进程，长提示词在同一个会话中分段发送。默认情况下，客户端工具定义随提示词传入。设置 `acp_tool_transport: mcp` 后，`agy` 可以通过 MCP 发现并调用这些工具，实际执行仍由客户端负责。显式携带 `conversation_id` 的请求走 `print` 模式。

从 seed 插件迁移时，使用新配置键 `cpa-agy-relay`，并为 AgyRelay 分配独立的账号目录。面板默认将账号保存在 `~/.agy-relay-accounts`。切换客户端的模型前缀后请新建对话，原插件的 MCP 调用和会话签名密钥仍属于原插件。

## 发送请求

沿用 CPA 的 API 密钥和服务地址。下面使用默认模型，可以直接把 `YOUR_CLIPROXY_API_KEY` 替换成自己的密钥。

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

ACP 把图片作为内容块交给 `agy`，也支持 `input_audio`、`video_url` 和 `file` 附件。在 `print` 模式下，插件会把 Base64 图片解码到 `<workdir>/.cliproxy_cache/images/` 供 `agy` 读取。若未配置 `workdir`，则使用系统临时目录。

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

客户端执行 `get_weather` 后，在下一次 Chat Completions 请求里附上工具结果，使用 `role: "tool"`，并将 `tool_call_id` 设为对应的调用 ID。需要让 `agy` 通过 MCP 发现工具时，参见[通过 MCP 提供客户端工具](#通过-mcp-提供客户端工具)。

### 继续会话

默认 ACP 模式下，客户端可以照常发送完整的 `messages` 历史。插件按聊天记录指纹查找当前账号下匹配的 ACP 会话，命中时复用。

在 `print` 模式下，如需续接 `agy` 原生会话，可以保存 `/v1/chat/completions` 的 JSON 响应或最后一个流式分片中的 `conversation_id`。下一轮通过请求体中的 `conversation_id` 或请求头 `X-AGY-Conversation-ID` 传回该值。插件会使用原账号，只向 `agy` 发送本轮新增内容。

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

原账号停用或额度耗尽后，该 ID 仍绑定原账号。旧版未签名的原生会话 ID 可用于直接登录到默认 `HOME` 的账号。迁移到托管账号时，在 `print` 模式下省略旧 ID 并发送一次聊天历史，即可获得绑定新账号的 ID。`print` 请求若一直省略 ID，每轮都会新建原生会话，由 CPA 按路由策略选取账号。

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

代理使用用户配置目录下的 `cpa-agy-relay/conversation.key` 为账号绑定的会话 ID 签名。重装或迁移时，要继续使用既有 ID，需要同时保留该文件和原账号的主目录。CPA 同时只启用一个调度器插件，原生会话续接和跨账号切换需要启用 AgyRelay 的调度器才能可靠地选择账号。

### 推理强度

可选值为 `low`、`medium`、`high`、`xhigh` 和 `max`，实际可用等级由模型决定。多个位置同时指定强度时，插件优先采用下列靠前的设置。

1. CPA 的括号后缀，例如 `agy-relay/gemini-4-hydrogen(xhigh)`。
2. 冒号后缀，例如 `agy-relay/default:xhigh` 或 `agy-relay/gemini-3.8-flash:high`。
3. 模型名自带的等级后缀，例如 `agy-relay/gemini-3.8-flash-medium`。插件会解析出基础模型和强度。
4. 请求体中的 `reasoning_effort`。在客户端有单独的强度选择器时，可以选基础模型名并通过该字段指定等级。
5. 请求头 `X-AGY-Effort` 或 `X-Reasoning-Effort`，其次是请求元数据中的 `reasoning_effort` 或 `effort`。
6. 插件配置中的 `reasoning_effort`，最后才是模型默认值。支持强度设置的 Gemini 默认 `high`，GPT-OSS 默认 `medium`。Claude 等不支持此设置的模型会省略 `--effort`。

## 配置项

除管理面板外，也可以通过 CPA 的 `config.yaml` 配置插件。下面示例为运行 CPA 的容器指定了 `agy` 的位置，其他选项使用默认值。

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cpa-agy-relay:
      enabled: true
      binary_path: "/opt/agy/bin/agy"
```

所有字段都位于 `plugins.configs.cpa-agy-relay` 下。下表中的「空」表示可以省略该项。

| 字段 | 默认值 | 用途 |
| --- | --- | --- |
| `binary_path` | `agy` | 官方 Antigravity CLI 的可执行文件名或绝对路径。 |
| `workdir` | 空 | `agy` 执行请求时的工作目录。应设为允许它访问的项目目录。 |
| `mode` | `acp` | `acp` 复用进程和匹配的会话。`print` 为每个请求启动进程。显式传入 `conversation_id` 时使用 `print`。 |
| `acp_tool_transport` | `prompt` | `prompt` 将客户端工具定义写入提示词。`mcp` 通过内嵌的 MCP 中继向 `agy` 提供工具。 |
| `print_timeout` | `30m` | 传给 `agy --print-timeout` 的时长，也限制一条 MCP 工具调用链的总时长。 |
| `reasoning_effort` | 空 | 未在请求中指定时采用的推理强度。 |
| `dangerously_skip_permissions` | `false` | 传入 `--dangerously-skip-permissions`，自动批准 Antigravity 工具的权限请求，包括文件写入和命令执行。 |
| `sandbox` | `false` | 对支持该参数的 CLI 传入 `--sandbox`。 |
| `limits_tracking` | `true` | 通过 `agy /usage` 查询额度，此查询不消耗模型 token。 |
| `limits_refresh_interval` | `1m` | 额度缓存有效期，最短 `10s`。出现额度错误后也会刷新。 |
| `enforce_limits` | `false` | 已知模型所在分组额度耗尽时，直接返回可重试的 HTTP 429（`agy_quota_exhausted`），省去启动 `agy` 的开销。部分付费方案可在额度用完后继续使用 AI 点数，因此默认关闭。 |
| `max_prompt_bytes` | `150000` | 按字节计算提示词上限，超过时按 `max_prompt_action` 处理。设为 `0` 会同时关闭超长处理和 ACP 分段。 |
| `max_prompt_action` | `stage` | `stage` 让 `print` 通过私有临时文件传递超长提示词。`error` 在 ACP 和 `print` 下都直接返回不可重试的 HTTP 413（`request_scoped`），客户端压缩上下文后可以重新请求。 |
| `stream_keepalive_interval` | `15s` | `agy` 开始处理一轮请求后，等待期间按此间隔发送内容为 `""` 的流式增量，避免客户端或反向代理空闲超时。最短 `15s`，`0s` 关闭。 |
| `conv_debug_file` | 空 | 记录 ACP 会话指纹查找与保存过程的 JSONL 文件路径。日志含消息片段，建议只在短时排障时开启。 |
| `accounts_dir` | 空 | 每个账号各占一个子目录。在面板添加账号时，留空会使用 `~/.agy-relay-accounts`。详见[多账号管理](#多账号管理)。 |

### ACP 如何发送长提示词

当 `max_prompt_bytes` 非零时，通过长度检查且超过 **112 KiB** 的文本会按 UTF-8 字符边界分段。插件按顺序向**同一个 `agy` 会话**发送各段。每发出一个中间段就取消该次生成，等待这一段处理结束，再发送下一段。最后一段才携带媒体附件，并把回答返回给客户端。使用 `prompt` 工具传输时，工具定义也占用这份文本预算。选择 `mcp` 可以单独传递工具定义。

分段依赖 `agy` 1.5.17 及以上版本保留已收到的文本。遇到需要分段的请求时，旧版本或无法识别的版本会返回 HTTP 413。若配置 `max_prompt_action: error`，超过 `max_prompt_bytes` 的请求会在分段前被拒绝。若配置 `max_prompt_bytes: 0`，插件一次发送全部文本，过长时可能被 `agy` 截断。

### Print 模式的执行与暂存

`print` 为每个请求启动独立的 `agy` 进程，从标准输入发送提示词，避免命令行参数长度上限，也不会在系统进程列表的命令行中显示提示词。非流式请求使用 `json` 输出，流式请求使用 `stream-json`。

```bash
printf '%s' '<prompt>' | agy --output-format json --print-timeout 30m --disable-slash-commands
printf '%s' '<prompt>' | agy --output-format stream-json --print-timeout 30m --disable-slash-commands
```

插件按请求添加 `--model`、`--effort` 或 `--conversation`。`--disable-slash-commands` 使客户端消息里的 `/usage` 等文本按普通提示词处理。

在测试过的 `agy` 版本中，单次内联提示词约超过 190–198 KB 后，末尾可能被截断，最新的用户消息也可能随之丢失。因此 `print` 默认在超过 `150000` 字节时写入私有临时文件，让 `agy` 读取。权限规则必须允许 `agy` 读取该路径。自 1.5.14 起，`auto` 模式允许读取。旧版 CLI 或 `ask` 规则可能阻止读取。

在 Unix 上，暂存根目录必须归当前用户所有，权限为 `0700`。在 Windows 上，它必须位于 `%LOCALAPPDATA%` 或用户配置文件目录内。若 `TEMP` 或 `TMP` 指向共享目录，插件会拒绝暂存。可以通过元数据 `agy_prompt_bytes`、`agy_prompt_staged_bytes` 以及响应头 `X-AGY-Prompt-Bytes`、`X-AGY-Prompt-Staged` 检查提示词大小和暂存情况。

## 用量与额度

Antigravity 按模型分组跟踪额度，例如 *Gemini Models* 和 *Claude and GPT models*。每组可包含每周额度和 5 小时额度。启用 `limits_tracking` 后，可以从管理接口和模型请求的响应头查看额度。

- **管理 API**　携带 CPA 管理密钥请求 `GET /v0/management/agy-relay/limits`。加上 `?refresh=1` 可跳过缓存，立即查询。返回结构见下例。
- **模型请求的响应头**　`X-AGY-Limit-Group` 指明模型分组。`X-AGY-Limit-Weekly-Remaining`、`X-AGY-Limit-Weekly-Reset`、`X-AGY-Limit-5h-Remaining` 和 `X-AGY-Limit-5h-Reset` 提供剩余额度和重置时间。要让客户端收到这些头，需设置 `requests.passthrough-headers: true`，旧版配置使用顶层的 `passthrough-headers: true`。
- **CPA 额度 API**　插件实现了 `quota_provider` 能力（`quota.fetch`）。CPA 的 `/v0/management/quota/*` 和 `/v0/management/plugins/cpa-agy-relay/quota` 可以通过 `auth_index` 查询指定 `agy-relay` 凭据的额度。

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

`agy` 返回额度错误时，插件将其转换为 HTTP 429，并保留 Antigravity 报告的 `retryable`，供 CPA 判断是否冷却账号或重试。`enforce_limits` 拒绝请求时还会提供 `retry_after_seconds`，CPA 可将其转换为 `Retry-After` 响应头。

无效请求体使用 `request_scoped`（HTTP 400），不会让账号进入冷却。`agy` 无法识别的模型使用 `model_not_found`（HTTP 404）。流式错误通过 `host.stream.close` 的 `error_detail` 传回，保留原 HTTP 状态。

## 多账号管理

`agy` 把登录状态、设置和会话保存在 `$HOME/.gemini/antigravity-cli` 中。多个账号需要各自独立的主目录。CPA 选定账号后，插件使用该账号的 `HOME` 启动 `agy`。Windows 上还会设置 `USERPROFILE`。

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
- 插件针对每个启用的账号独立运行 `agy models`，在模型目录锁之外完成发现。各账号拥有独立的 `agy` 设置、MCP 服务和插件，共享同一个 `workdir`。

## 通过 MCP 提供客户端工具

`acp_tool_transport` 默认是 `prompt`。若希望 `agy` 通过原生工具接口读取客户端的函数定义，可以在管理面板里选择 `mcp`，也可以在现有 CPA 配置中设置。此用法已用 `agy` 1.5.20 验证。

```yaml
plugins:
  configs:
    cpa-agy-relay:
      mode: acp
      acp_tool_transport: mcp
```

1. 收到带工具的请求后，AgyRelay 启动本轮专用的 `agy acp --ide-mcp-port` 进程。`agy` 通过内嵌的标准输入输出（stdio）中继获取工具名称、参数结构和描述。插件会按工具目录的大小预算缩短过长的描述。如果参数结构本身就超出预算，则返回 HTTP 413。对话文本仍可独立分段。
2. 当 `agy` 调用工具时，CPA 向客户端返回工具调用和唯一 ID。客户端按自身权限执行工具，并通过 Responses 或 Chat Completions 接口带回对应 ID 和结果。服务端会保持原来的 `agy` 请求，收到结果后继续生成，或发起下一次工具调用。
3. 一个工具结果最多等待 **150 秒**，整条调用链受 `print_timeout` 限制，同时最多有 **4 条**活跃的调用链。过期或已经答复的调用返回 HTTP 409。工具目录发生变化时，可以根据请求提供的聊天记录重放。
4. 本轮回答结束后，专用进程退出。下一轮带工具的用户请求会重新启动进程。普通 ACP 请求可复用常驻进程，`print` 模式则每个请求都会启动新进程。

## 工作目录与权限

`workdir` 是整个插件实例共享的工作目录。一个 CPA 实例需要服务多个不相关的仓库时，可以指定共同的上级目录，或将仓库分配给不同实例。

`dangerously_skip_permissions` 默认关闭。开启后，Antigravity 可以自动批准文件写入、Shell 命令等工具调用。优先使用 Antigravity 的细粒度权限规则。远程请求可以让 `agy` 在配置的工作目录中执行操作，其权限取决于 CPA 进程的操作系统用户和 Antigravity 的权限策略。对外开放实例前，应确认这些权限适合实际使用者。进程生命周期、进程组隔离和沙箱的详细说明见[安全文档](../SECURITY.md)。

## 为什么使用官方 CLI

Google 将 Antigravity CLI 的无头模式作为脚本和 CI 使用的程序化接口，支持 JSON/NDJSON 输出、模型选择、权限控制以及由标准输入驱动的会话。AgyRelay 通过这些 CLI 接口工作。Google 登录、账号会话、模型访问、权限检查以及与上游服务的通信均由 `agy` 管理，插件无需获取账号的会话令牌。

## 开发与测试

源码构建需要 Go 1.23 或更高版本、Make 和 C 编译器。用 `make package` 可以在 `dist/` 下生成 ZIP 安装包和 SHA-256 校验文件。发布工作流覆盖 Linux、macOS、Windows 的 amd64 和 arm64，插件已在 CPA v8.0.72 上测试。

插件本身不依赖第三方 Go 包。在仓库根目录运行以下命令即可验证本地构建。

```bash
make test
make smoke
```

`make test` 运行 Go 测试，包括 MCP 中继和跨两次客户端请求的工具调用往返。`make smoke` 构建动态库并检查 CPA 插件 ABI。要单独验证账号页及其语言切换，可运行 `node --test scripts/accounts_page_test.mjs`。

## 贡献

欢迎提交 Issue 或 Pull Request。参与开发前请阅读贡献指南，报告安全问题请按安全文档中的流程进行。[贡献指南](../CONTRIBUTING.md) · [安全文档](../SECURITY.md)

## 许可证

本项目采用 MIT 许可证。[LICENSE](../LICENSE)
