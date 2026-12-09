# AgyRelay

English · [简体中文](README.zh-CN.md)

AgyRelay connects CLIProxyAPI (CPA) to Google Antigravity through the official `agy` executable. CPA registers the plugin as **`cpa-agy-relay`** and publishes models under **`agy-relay/`**, for example `agy-relay/gemini-4-neon`. The models available to each account come from its own CLI session.

AgyRelay sends every model request through ACP. The plugin reuses an `agy acp` process for ordinary requests and sends long prompts in parts within the same session. By default, AgyRelay exposes client tools through MCP. DeepSeek Harness tool requests and catalogs over 54,000 bytes use prompt transport, which reuses unchanged tool definitions in the same live session.

CPA forwards `/v1/responses` requests to AgyRelay in OpenAI Responses format. Its built-in translators also let Chat Completions, Claude Messages and Gemini clients use the same executor. Each enabled `agy-relay` credential provides access to its signed-in account home. The official CLI handles Google sign-in and upstream requests.

The executor advertises CPA’s `responses` and `codex` format names for the same Responses codec. It accepts ordered input items, assistant phases, instructions, client function and custom tools, namespaces and client-executed tool search. Send tool results with the original `call_id`. Streams end with `response.completed` on success and `response.incomplete` when agy reports its token limit.

Use full input history or the signed `conversation_id` to continue. AgyRelay supports foreground, stateless generation. Codex may include OpenAI-hosted `web_search` with every request. AgyRelay skips this optional declaration and keeps the client tools available. A request that requires hosted search returns HTTP 400. Stored Responses (`previous_response_id`), opaque reasoning replay and hosted `file_search` also return a request error. JSON output constraints are passed to agy and checked locally. For a requested output-token cap, the relay prompts agy and checks the returned usage. These constraints can delay streamed text until the turn finishes.

AgyRelay is an independently maintained derivative of [CLIProxy Antigravity](https://github.com/adeebahmad01/cliproxy-antigravity). It retains the upstream Git history, MIT license and third-party notices.

## Requirements & Platform Support

- CLIProxyAPI v8 with dynamic-library plugin support (tested against v8.0.72)
- The official Antigravity CLI installed and available as `agy` (or `agy.exe` on Windows), or configured via `binary_path`
- An authenticated Antigravity CLI session (`agy` should work normally before using the plugin)
- Go 1.23 or later, Make and a C compiler for source builds. Release targets include Linux, macOS and Windows on both amd64 and arm64.

See [SECURITY.md](SECURITY.md) for full details on process lifecycle management, process group isolation, and execution sandboxing.

CLIProxyAPI's Linux `no-plugin` build cannot load dynamic-library plugins.

## Install in CLIProxyAPI

### Build and install

```sh
git clone https://github.com/longafterx/cpa-agy-relay.git
cd cpa-agy-relay
make build
```

Copy the resulting `cpa-agy-relay.so` (Linux), `cpa-agy-relay.dylib` (macOS) or `cpa-agy-relay.dll` (Windows) into CPA's `plugins/` directory. The Makefile embeds a target-platform MCP relay inside the library. To produce a ZIP and checksum locally, run `make package`.

### Configuration

1. Ensure the library is located in CLIProxyAPI's plugin directory. The basename must remain `cpa-agy-relay`.
2. Enable the plugin in `config.yaml`:

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cpa-agy-relay:
      enabled: true
      binary_path: "agy"
      workdir: "/absolute/path/to/your/project"
      request_timeout: "30m"
      dangerously_skip_permissions: false
      sandbox: false
      reasoning_effort: "high" # optional default: low | medium | high | xhigh | max
      limits_tracking: true # track Antigravity usage limits through the installed CLI
      limits_refresh_interval: "1m"
      enforce_limits: false # reject requests with 429 when the model's quota group is exhausted
```

3. Start CPA, open **AgyRelay accounts** in its management panel, and sign in. Use `/v1/models` to see the `agy-relay/` models available to this account. The built-in `agy-relay/default` selects the account's default model.

If you previously used the seed plugin, add AgyRelay under its own config key and use a separate account directory (the panel defaults to `~/.agy-relay-accounts`). Select `agy-relay/<model>` in your client. Start a new chat after switching providers because active MCP calls and conversation signing keys belong to the plugin that created them.

## Example request

Use the same API key and base URL you normally use for CLIProxyAPI:

```bash
curl http://127.0.0.1:8317/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer YOUR_CLIPROXY_API_KEY' \
  -d '{
    "model": "agy-relay/gemini-3.8-flash-high",
    "messages": [
      {"role": "user", "content": "Explain what this repository does in one paragraph."}
    ]
  }'
```

Streaming works with the normal Chat Completions shape:

```json
{
  "model": "agy-relay/gemini-3.8-flash-high",
  "stream": true,
  "stream_options": {"include_usage": true},
  "messages": [{"role": "user", "content": "Write a short Go example."}]
}
```

### Multimodal Vision / Image Support

Clients can pass images using OpenAI-format `image_url` blocks (including base64 data URLs):

```json
{
  "role": "user",
  "content": [
    {"type": "text", "text": "Describe this architecture diagram."},
    {
      "type": "image_url",
      "image_url": {"url": "data:image/png;base64,iVBORw0KGgo..."}
    }
  ]
}
```

The plugin sends images to agy as ACP image blocks.

### Client-Side Tool Calling

When client applications (like Cline, RooCode, or Cursor) provide OpenAI `tools[]`, the plugin activates structured tool-calling mode. If the model invokes a tool, the response returns standard OpenAI `tool_calls`:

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

The client application can execute the function and pass the result back with `role: "tool"`.

### Conversation Resumption

An explicit ID resumes the live ACP session. After a restart, AgyRelay asks agy to restore it using `session/resume` or `session/load`, depending on the capabilities advertised by the installed CLI. If agy cannot restore an old ID, omit it and send the conversation history to start a new session.

On `/v1/chat/completions`, save the `conversation_id` returned in the JSON response or in the final stream chunk. Pass it back in the JSON body or via `X-AGY-Conversation-ID` to resume on the same account:

```bash
curl http://127.0.0.1:8317/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer YOUR_CLIPROXY_API_KEY' \
  -d '{
    "model": "agy-relay/gemini-3.8-flash-high",
    "conversation_id": "YOUR_PREVIOUS_CONVERSATION_ID",
    "messages": [
      {"role": "user", "content": "What was the previous answer?"}
    ]
  }'
```

The plugin sends only the new turn to `agy`. It won't resume an account's native session on a different account, even if the original account is disabled or out of quota. Legacy raw session IDs still work with the direct, default-HOME login. With managed accounts, omit a legacy ID and send the history once to get a new, account-bound ID.

Clients that always send the full `messages` history can leave out the ID. The plugin reuses a matching conversation on the selected account or starts a new session.

#### Continue on another account

Send the saved ID with `X-AGY-Continue-On-Another-Account: true`, plus either the prior conversation in `messages` or an `agy_replay_summary` and the latest turn:

```bash
curl http://127.0.0.1:8317/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer YOUR_CLIPROXY_API_KEY' \
  -H 'X-AGY-Continue-On-Another-Account: true' \
  -d '{
    "model": "agy-relay/gemini-3.8-flash-high",
    "conversation_id": "YOUR_PREVIOUS_CONVERSATION_ID",
    "agy_replay_summary": "We compared two designs and chose the simpler one.",
    "messages": [{"role": "user", "content": "What should I implement first?"}]
  }'
```

This starts a new native session on a different eligible account. It replays only the context you supply; it does not move files, settings, or native session state. Save the **replacement** `conversation_id` and omit the handoff header on later turns. If no other account can serve the model, the request fails rather than starting over on the original account. The management page manages accounts, not chats; a chat client can use this API to offer its own handoff action.

Account-bound IDs are signed by this proxy. Keep its user-config `cpa-agy-relay/conversation.key` file across reinstalls or moves if you need existing IDs to work, along with the original account homes. CLIProxyAPI currently activates only one scheduler plugin; AgyRelay's scheduler must be active for reliable account selection on native resumes and handoffs.

### Reasoning Effort

Reasoning effort can be configured via:

1. **Embedded Model Suffix**: Selecting models like `gemini-4-hydrogen-xhigh`, `gemini-3.8-flash-high`, `gemini-3.8-flash-medium`, or `gemini-3.8-flash-low` automatically splits the last part (`low`, `medium`, `high`, `xhigh`, `max`) into reasoning effort and routes to the clean base model (`gemini-4-hydrogen`, `gemini-3.8-flash`).
2. **Base Model Selection**: Selecting clean base models directly (e.g. `agy-relay/gemini-4-hydrogen`, `agy-relay/gemini-3.8-flash`, `agy-relay/gpt-oss-120b`) and configuring reasoning effort via UI selectors or request body (`"reasoning_effort": "low" | "medium" | "high" | "xhigh" | "max"`).
3. **Explicit Overrides**: CLIProxyAPI thinking suffixes such as `agy-relay/gemini-4-hydrogen(xhigh)`, or colon suffixes such as `agy-relay/gemini-4-hydrogen:max`, `agy-relay/gemini-3.8-flash:high`, and `agy-relay/default:xhigh`.
4. **Headers & Metadata**: Request headers (`X-AGY-Effort`, `X-Reasoning-Effort`) or metadata fields.
5. **Intelligent Fallbacks**: If no effort is specified for models requiring an effort flag, sensible defaults (such as `high` for Gemini and `medium` for GPT-OSS) are applied automatically, while models that do not support reasoning effort (such as Claude) use the base model. Requested levels must be supported by the target model.

## Configuration

| Field | Default | Description |
| --- | --- | --- |
| `binary_path` | `agy` | Official Antigravity CLI executable or absolute path. |
| `workdir` | empty | Working directory given to the `agy` process. Set this to the project that Antigravity is allowed to work in. |
| `request_timeout` | `30m` | Time budget for an ACP turn or a native MCP tool chain. Use a positive duration. |
| `dangerously_skip_permissions` | `false` | Adds `--dangerously-skip-permissions`. This auto-approves all Antigravity tool permission requests. |
| `sandbox` | `false` | Adds Antigravity's `--sandbox` flag. |
| `reasoning_effort` | empty | Default reasoning effort for ACP model selection (`low`, `medium`, `high`, `xhigh`, `max`). |
| `limits_tracking` | `true` | Track account quota through the CLI (agy 1.1.11 or later). A lookup consumes no model tokens. |
| `limits_refresh_interval` | `1m` | How long cached limits stay fresh (minimum `10s`). Limits are also refreshed after any quota error. |
| `enforce_limits` | `false` | Reject requests with HTTP 429 (`agy_quota_exhausted`, retryable) when the model's quota group is known to be exhausted, without starting `agy`. Off by default because paid plans may continue on AI credits after a limit is reached. |
| `max_prompt_bytes` | `150000` | Byte threshold for the `error` action. Setting this to `0` disables rejection and ACP segmentation. |
| `max_prompt_action` | `split` | `split` accepts long prompts. `error` rejects prompts above the byte threshold with HTTP 413. Both segment accepted text over 112 KiB when the threshold is nonzero. |
| `stream_keepalive_interval` | `15s` | Optional duration (minimum `15s`; `0s` disables) to emit no-op streaming content deltas (`""`) while waiting on `agy` after turn initialization, preventing idle client or reverse-proxy timeouts on long turns. |
| `acp_tool_transport` | `mcp` | Use native MCP for catalogs up to 54,000 bytes. DeepSeek Harness tool requests and larger catalogs use prompt transport. Select `prompt` to always send tools in the prompt. |
| `conv_debug_file` | empty | Optional JSONL log file path for troubleshooting ACP session lookup/store fingerprints (contains message excerpts; enable only during short debugging sessions). |
| `accounts_dir` | empty | Directory holding one agy home per account. Accounts added from the panel go here (`~/.agy-relay-accounts` when empty). See [Multiple accounts](#multiple-accounts). |

With a nonzero `max_prompt_bytes`, accepted text larger than 112 KiB is split at UTF-8 boundaries. The plugin sends each part to the same agy session. It cancels generation for each intermediate part and waits for the prompt to finish. Only the final part carries media and streams the answer. The text budget includes any client tool definitions sent in that prompt.

This works with agy 1.5.17 or later. Older or unrecognized versions return HTTP 413 for text requiring multiple parts. With `max_prompt_action: error`, text above the configured limit is rejected before splitting. Setting `max_prompt_bytes: 0` sends all text inline in one prompt and allows agy's own truncation to apply.


### Usage limits

Antigravity groups models (for example *Gemini Models* and *Claude and GPT models*) and gives every group a weekly limit and a 5-hour limit. With `limits_tracking` enabled, the plugin uses `agy usage --json` on agy 1.5.22 and later. On versions 1.1.11 through 1.5.21 it runs the built-in quota command `agy -p /usage --output-format json`. Both return the same quota report. The plugin exposes it in three places:

- **Management API** — `GET /v0/management/agy-relay/limits` (requires the CLIProxyAPI management key; add `?refresh=1` to bypass the cache):

  ```json
  {
    "provider": "agy-relay",
    "tracking": true,
    "fetched_at": "2026-11-15T14:20:00Z",
    "groups": [
      {
        "name": "Gemini Models",
        "description": "Models within this group: Gemini 3.8 Flash",
        "buckets": [
          {"id": "gemini-weekly", "window": "weekly", "remaining_fraction": 0.93, "reset_time": "2026-11-21T06:20:27Z"},
          {"id": "gemini-5h", "window": "5h", "remaining_fraction": 1, "reset_time": "2026-11-15T19:16:01Z"}
        ]
      }
    ]
  }
  ```

- **Response headers** on every completion, for the requested model's group: `X-AGY-Limit-Group`, `X-AGY-Limit-Weekly-Remaining`, `X-AGY-Limit-Weekly-Reset`, `X-AGY-Limit-5h-Remaining`, `X-AGY-Limit-5h-Reset`. CLIProxyAPI forwards them to clients only when `requests.passthrough-headers: true` is set (`passthrough-headers: true` in legacy config files).
- **CLIProxyAPI quota API** — the plugin implements the `quota_provider` capability (`quota.fetch`), so the host's `/v0/management/quota/*` and `/v0/management/plugins/cpa-agy-relay/quota` endpoints work for any auth record whose provider is `agy-relay` (they require an `auth_index`).

Quota errors from `agy` are returned as HTTP 429 with `retryable` set from Antigravity's own error report, so CLIProxyAPI can cool down and retry correctly. When `enforce_limits` rejects a request, the error also carries `retry_after_seconds` until the bucket resets, which CLIProxyAPI turns into a `Retry-After` header.

Errors use the codes CLIProxyAPI's routing pipeline understands: malformed client payloads are `request_scoped` (HTTP 400, no credential cooldown), and models `agy` does not recognise are `model_not_found` (HTTP 404). Streaming failures are reported through `host.stream.close` with a structured `error_detail`, so they keep their HTTP status instead of collapsing into a generic 500.

### Multiple accounts

agy keeps its login, settings and conversations in `$HOME/.gemini/antigravity-cli`. To use several Antigravity accounts, give each its own home directory. The plugin runs `agy` with `HOME` (and `USERPROFILE` on Windows) set to the home of the account CLIProxyAPI selected.

#### Adding accounts from the CLIProxyAPI panel

The plugin adds an **AgyRelay accounts** entry to the management panel's sidebar. It lists every account with its usage limits and lets you add, disable and remove accounts:

1. Click **Add account**, then copy the Google sign-in URL (for example to open it in another browser profile) or click **Open Google sign-in**, and sign in with the account to add.
2. Google then shows an authorization code. Copy it and paste it into the panel.

An **AgyRelay** provider entry also appears on the panel's OAuth login page. It runs the same flow, but the panel's callback box there expects the full `antigravity.google/oauth-callback` URL rather than just the code, so the sidebar page is the easier way.

Behind the scenes the plugin starts the official `agy` sign-in in a new home under `accounts_dir` (default `~/.agy-relay-accounts`) and types the pasted code into it. The tokens are exchanged and stored by `agy` itself; the plugin never sees them. CLIProxyAPI then saves an auth file pointing at the new home. Adding accounts from the panel requires Linux or macOS.

The accounts page uses a remembered management-panel login on the same origin. It accepts the current CPAMC `enc::v2::` storage format and its legacy format. Open the management panel with **Remember password** enabled to use the accounts sidebar.

Use **Hide email addresses** before sharing your screen. The page shows numbered accounts and hides auth filenames and home paths, which can also contain email addresses. The preference is kept in your browser; it does not redact the management API or change how accounts are stored.

#### Adding accounts by hand

1. Sign in to each account in its own home:

   ```bash
   mkdir -p ~/.agy-relay-accounts/work ~/.agy-relay-accounts/personal
   HOME=~/.agy-relay-accounts/work agy       # complete the login, then exit
   HOME=~/.agy-relay-accounts/personal agy
   ```

2. Point the plugin at the directory:

   ```yaml
   plugins:
     configs:
       cpa-agy-relay:
         accounts_dir: "~/.agy-relay-accounts"
   ```

When the plugin is registered or reconfigured, it writes an `agy-relay-<email>.json` auth file to CLIProxyAPI's `auth-dir` for every signed-in account that doesn't have one yet:

```json
{
  "type": "agy-relay",
  "email": "work@example.com",
  "label": "work@example.com",
  "home": "/home/me/.agy-relay-accounts/work",
  "disabled": false
}
```

You can also write these files yourself instead of using `accounts_dir`. An agy auth file without `home` uses the CLIProxyAPI process's own HOME. Automatic import reads signed-in homes under the configured `accounts_dir`.

For requests without a native conversation ID, CLIProxyAPI chooses an eligible account using `routing.strategy`. `round-robin` (the default) rotates requests between eligible accounts of the same priority; `fill-first` prefers the first eligible account. On hosts that support `weighted-round-robin`, set that strategy and add a numeric `weight` to each auth file (for example, `3` and `1` for a roughly 75/25 request split). This divides requests, not tokens. Usage limits and quota cards are separate per account.

Things to know:

- New chats follow your routing strategy. [Native resumes](#conversation-resumption) stay with the original account unless your client explicitly replays the chat on another account.
- **Disable** keeps an auth record out of rotation without removing its sign-in, and retires its account-specific model registration. With no enabled `agy-relay` auth records, no `agy-relay/` models are registered. Disable the plugin to stop serving `agy-relay/` requests entirely.
- **Remove** deletes the auth file but keeps the signed-in agy home. The plugin writes a `.cpa-agy-relay-auth-file-issued` marker inside each issued account home so `accounts_dir` will not recreate a panel-deleted auth file on restart or reload (remove the marker file if you want `accounts_dir` to re-import it).
- The plugin discovers models through each enabled account’s ACP session and falls back to `agy models` if ACP discovery fails.
- Each home has its own agy settings, MCP servers and plugins. The `workdir` is shared.

### Permission safety

`dangerously_skip_permissions` is deliberately **off by default**. When enabled, Antigravity can auto-approve tool calls including file writes and shell commands. Prefer Antigravity's scoped permission rules when possible.

Do not expose a CLIProxyAPI instance using this plugin to untrusted users unless you understand the consequences. A remote prompt may cause the `agy` process to operate on the configured `workdir` according to the permissions of the OS user running CLIProxyAPI and the permission policy configured in Antigravity.

## Compatibility and limitations

### Working directory

`workdir` is currently global for the plugin configuration. If one CLIProxyAPI instance serves several unrelated repositories, set `workdir` to a shared base path or configure per-instance plugins.

### Latency

Ordinary ACP turns can reuse a resident process. A tool-enabled MCP turn starts a dedicated process and keeps it for that tool-call chain.

## Why this approach?

The project deliberately avoids turning an Antigravity account session into a reusable OAuth-backed HTTP provider. **Authentication, account sessions, model access, permissions, and communication with Antigravity remain managed by the official agy CLI.** The plugin executes the official `agy` executable, and `agy` handles authentication, sessions, and upstream service communication.


## Development

```bash
make test
make smoke
```

### Native client tools

Native MCP is the default and has been tested with agy 1.5.20. To always use prompt transport, select `prompt` in the plugin settings or use the following CPA configuration.

```yaml
plugins:
  configs:
    cpa-agy-relay:
      acp_tool_transport: prompt
```

For DeepSeek Harness (identified by its `deepseek-harness/<version>` User-Agent), new tool requests use prompt transport so each response carries its own upstream token usage. A previously issued native MCP call ID still resumes the original turn.

For other clients with `mcp`, AgyRelay applies `tool_choice` and measures the complete serialized MCP catalog before starting the turn. At **54,000 bytes or less**, a private `agy acp --ide-mcp-port` process receives the catalog through the embedded stdio relay. Above that budget, AgyRelay selects prompt transport for the request. The first turn sends the full tool descriptions and parameter schemas. Later turns in the same live session send a short reminder while the definitions and calling constraints match. A changed catalog or a session replay sends the full current definitions again. The usual prompt size and segmentation settings apply.

When agy calls a tool, CPA returns a client tool call with a unique ID. Send the result with that ID through the usual Responses or Chat Completions API. The client executes the tool under its own permissions. The server keeps the original agy prompt open for the result. A chain can call several tools in succession. Each result has a 150-second deadline and the entire chain uses `request_timeout`. Up to four chains can be live at once. Expired and already answered calls return HTTP 409. A changed tool catalog can be replayed from the supplied transcript. When the answer finishes, the dedicated process exits. A new tool-enabled user turn pays its startup cost again.

Run `make test` for the relay and two-request round-trip tests.

Go downloads the pinned JSON Schema validator when building the plugin.

## Contributing

Issues and pull requests are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) first. Security reports should follow [SECURITY.md](SECURITY.md).

## License

MIT. See [LICENSE](LICENSE).
