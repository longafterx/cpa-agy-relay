# AgyRelay

English · [简体中文](README.zh-CN.md)

AgyRelay connects CLIProxyAPI (CPA) to Google Antigravity through the official `agy` executable. CPA registers the plugin as **`cpa-agy-relay`** and publishes models under **`agy-relay/`**, for example `agy-relay/gemini-4-neon`. The models available to each account come from its own CLI session.

AgyRelay sends model requests through ACP. Ordinary requests can reuse a resident process. Client tools use native MCP by default, including large catalogs. Clients approve and execute each action. Optional batching can deliver several independent actions in a single response.

CPA forwards `/v1/responses` requests to AgyRelay in OpenAI Responses format. Its built-in translators also let Chat Completions, Claude Messages and Gemini clients use the same executor. Each enabled `agy-relay` credential provides access to its signed-in account home. The official CLI handles Google sign-in and upstream requests.

The executor advertises CPA’s `responses` and `codex` format names for the same Responses codec. It accepts ordered input items, assistant phases, instructions, client function and custom tools, namespaces and client-executed tool search. Send tool results with the original `call_id`. Streams end with `response.completed` on success and `response.incomplete` when agy reports its token limit.

When `agy` reports a nonempty context window, the final Responses object includes `"agy_context": {"used": 19715, "size": 1048576}` (example token counts). This is the latest reported occupancy, which can include generated output and shrink after compaction. Use `usage` for cumulative token accounting. If `agy_context` is absent, occupancy is unknown.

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

For Responses requests, use `input_file` with `filename` and `file_data` for PDFs, `input_audio` with `input_audio.data` and `input_audio.format` for audio, and `input_video` with `video_url` for video. Use base64 data URLs for PDFs and video and plain base64 for audio.

The relay sends audio as an ACP `audio` block when `agy` advertises `audio`, and documents and video as embedded `resource` blocks when it advertises `embeddedContext`. Otherwise it sends a local `resource_link`, which some models cannot read. The relay stages these files in its private media cache. Each file can contain up to 100 MiB of decoded data, with a 256 MiB total for embedded attachments per prompt. Repeated references count each time. The relay verifies embedded attachments before sending the first text segment. Model and gateway limits may be lower.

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
| `workdir` | empty | Base directory for media handling and session scoping. ACP processes and sessions use private directories. |
| `request_timeout` | `30m` | Time budget for an ACP turn or a native MCP tool chain. Use a positive duration. |
| `dangerously_skip_permissions` | `false` | Legacy setting accepted for compatibility. Forwarded ACP requests always enforce client permissions. |
| `sandbox` | `false` | Adds Antigravity's `--sandbox` flag. |
| `reasoning_effort` | empty | Default reasoning effort for ACP model selection (`low`, `medium`, `high`, `xhigh`, `max`). |
| `limits_tracking` | `true` | Track account quota through the CLI (agy 1.1.11 or later). A lookup consumes no model tokens. |
| `limits_refresh_interval` | `1m` | Cache and retry interval for passive quota checks (minimum `10s`). A window reset or a quota error during generation triggers an earlier check on the next read. |
| `enforce_limits` | `false` | Reject requests with HTTP 429 (`agy_quota_exhausted`, retryable) when the model's quota group is known to be exhausted, without starting `agy`. Off by default because paid plans may continue on AI credits after a limit is reached. |
| `max_prompt_bytes` | `150000` | Byte threshold for the `error` action. Zero disables segmentation. Tool definitions in context must still fit in one block when segmentation is disabled. |
| `max_prompt_action` | `split` | `split` accepts long prompts. `error` rejects prompts above the byte threshold with HTTP 413. Both segment accepted text over 112 KiB when the threshold is nonzero. |
| `stream_keepalive_interval` | `15s` | Optional duration (minimum `15s`; `0s` disables) to emit no-op streaming content deltas (`""`) while waiting on `agy` after turn initialization, preventing idle client or reverse-proxy timeouts on long turns. |
| `acp_tool_transport` | `mcp` | Keep tool calls native at all catalog sizes. Select `prompt` for isolated text-based tool calling. |
| `mcp_batch` | `false` | Offer up to eight independent actions per MCP request if the client explicitly sets `parallel_tool_calls: true`. |
| `mcp_result_timeout` | `5m` | Maximum wait for one native client result or a whole batch, capped by the remaining `request_timeout`. Accepts positive durations such as `180s`. |
| `mcp_max_concurrent` | `4` | Maximum live native MCP chains across all accounts in this plugin process. Use a positive integer. |
| `mcp_max_concurrent_per_account` | `0` | Maximum live native MCP chains per resolved AGY home. Use a nonnegative integer. Zero applies only the global limit. |
| `conv_debug_file` | empty | Optional JSONL log file path for troubleshooting ACP session lookup/store fingerprints (contains message excerpts; enable only during short debugging sessions). |
| `accounts_dir` | empty | Holds one agy home per account. Panel logins default to `~/.agy-relay-accounts`. Keep this directory outside CPA's `auth-dir`. See [Multiple accounts](#multiple-accounts). |

With a nonzero `max_prompt_bytes`, accepted text larger than 112 KiB is split at UTF-8 boundaries. The plugin sends each part to the same agy session. It cancels generation for each intermediate part and waits for the prompt to finish. Only the final part carries media and streams the answer. The text budget includes any client tool definitions sent in that prompt.

This requires agy 1.5.17 or later. Older or unrecognized versions return HTTP 413 for text requiring multiple parts. With `max_prompt_action: error`, text above the configured limit is rejected before splitting. With `max_prompt_bytes: 0`, a prompt carrying tool definitions or native tool instructions over the 112 KiB inline budget returns HTTP 413. Other inline text may be truncated by agy.

CPA receives prompt measurements through `usage_measurements`. These stay out of client responses and token accounting. An ordinary prompt counts as one part. Returning a tool result on a live MCP chain does not count the original prompt again.

| Measurement | Meaning |
| --- | --- |
| `acp.prompt_bytes` | UTF-8 bytes across parts, including continuation markers and excluding media. |
| `acp.prompt_parts` | Written prefixes plus the final part when ready. A version check failure counts zero parts. |
| `acp.seed_ms` | Prefix preparation and delivery time, including the final 150 ms wait before generation. |
| `acp.seed_cancel_count` | Prefix cancellation attempts, including retries. A prefix that finishes early may need none. |
| `acp.seed_failures` | Failed segmentation attempts, including unsupported versions and interruptions. |

Prefix failures log counts without prompt content. Failed streams also carry the measurements at close when available. Non-streaming error envelopes have no measurement field. Size checks that reject a request before segmentation do not count as prefix failures.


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

- **Response headers** for the requested model's group when quota data is available include `X-AGY-Limit-Group`, `X-AGY-Limit-Weekly-Remaining`, `X-AGY-Limit-Weekly-Reset`, `X-AGY-Limit-5h-Remaining`, and `X-AGY-Limit-5h-Reset`. CLIProxyAPI forwards them to clients only when `requests.passthrough-headers: true` is set (`passthrough-headers: true` in legacy config files).
- **CLIProxyAPI quota API** — the plugin implements the `quota_provider` capability (`quota.fetch`), so the host's `/v0/management/quota/*` and `/v0/management/plugins/cpa-agy-relay/quota` endpoints work for any auth record whose provider is `agy-relay` (they require an `auth_index`).

Each `quota.fetch` requests a fresh report, including on page load. If the check fails, the CPA quota page shows an error. The AgyRelay accounts page labels any previous values with the last successful check time. In the plugin's management API, check `error` even on HTTP 200. On failure, `fetched_at` stays at the last success and expired windows have `remaining_fraction: null`. With no history, the limits endpoint returns HTTP 502.

Concurrent checks for the same account share one CLI invocation. Chat requests refresh in the background and omit quota headers after a failed check. With `enforce_limits` enabled, a known exhausted window still applies until it resets.

Quota errors from `agy` during generation are returned as HTTP 429 with `retryable` set from Antigravity's own error report, so CLIProxyAPI can cool down and retry correctly. When `enforce_limits` rejects a request, the error also carries `retry_after_seconds` until the bucket resets, which CLIProxyAPI turns into a `Retry-After` header.

Malformed client payloads return `request_scoped` (HTTP 400) without a credential cooldown. AgyRelay returns `model_not_found` (HTTP 404) only when a new ACP session lists other models, omits the requested model and its effort variants, and `agy` explicitly rejects the selection.

If the catalog is empty, fails to load or contradicts the selection error, the plugin retries setup once for a new session before sending any prompt or tool result. If discovery still fails, it returns `agy_model_discovery_failed` (HTTP 503) with `retry_after_seconds: 5`. This retry never starts a new conversation for an explicit session ID.

Native MCP also waits for a successful `tools/list` reply before starting stream keepalives or sending any prompt segment. A 20-second catalog timeout follows the same retry rule and returns `agy_mcp_catalog_unavailable` (HTTP 503) if it persists. When exposing client tools, the relay checks the current process's startup diagnostics for `Failed to poll FetchAvailableModels` even if model selection succeeded. AGY can still advertise models after this failure while omitting client tools. The CLI log is private to this attempt and removed with its temporary directory. ACP does not report the final tool list seen by the model.

### Multiple accounts

agy keeps its login, settings and conversations in `$HOME/.gemini/antigravity-cli`. To use several Antigravity accounts, give each its own home directory. The plugin runs `agy` with `HOME` (and `USERPROFILE` on Windows) set to the home of the account CLIProxyAPI selected.

**Keep `accounts_dir` outside CPA's `auth-dir`.** Using the same directory or a subdirectory lets CPA's recursive JSON scan pick up internal agy files. The OAuth panel may then show extra accounts marked `module` or `Unknown`. AgyRelay logs a warning when it detects this layout and leaves the files in place.

With Docker or Oh My CPA, mount persistent storage for both directories. For example, use `/data/auth` for `auth-dir` and `/data/agy-accounts` for `accounts_dir` on the same volume. To move existing accounts, stop CPA, move the agy account homes, update `accounts_dir` and the `home` field in each affected `agy-relay-*.json` file under `auth-dir`, then restart CPA.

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

All forwarded ACP requests use a private process and session directory, disable default customizations and keep automatic approvals off. A pre-tool hook blocks local tools. Only active, registered ide-tools functions can receive one-time MCP approval. Prompt mode denies all native tools, including during format repair. Missing or changed hook configuration stops prompt delivery.

These checks rely on the installed CLI honoring its hooks. Restrict access to the service and run it with minimal operating system privileges.

## Compatibility and limitations

### Working directory

The plugin uses `workdir` for media handling and session identity. Clients retain their own working directories and file access policies.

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

With `prompt` transport, send the complete current tool list on every request. When an explicit conversation ID matches a live session with the same instructions and tool policy, the relay can send `agy` just the active names, removals, and new or changed definitions. The relay checks returned calls against the current list. If it must reopen the session, it sends the full catalog.

When agy advertises the ACP `turnUsage` capability (verified with agy 1.5.31), AgyRelay keeps cumulative token counts in memory for the current prompt. Each native MCP handoff reports the increase in input, cached input, output and reasoning tokens. Reasoning is part of output. When one generation calls several tools, only the first handoff reports that generation’s usage. The final response reports the remaining usage. Cancellation preserves counts already returned.

Older versions without `turnUsage` use the session’s compact transcript for input, cached input and output. The transcript has no separate reasoning count, so AgyRelay omits the breakdown when it cannot attribute it to a generation. If the transcript is unavailable, the final ACP response supplies the usage.

If `thoughtTokens` is missing, the plugin preserves valid input, cached input and output. It omits the reasoning breakdown when either boundary is unknown and reports `mcp.reasoning_unknown` to CPA. An explicit zero is preserved. A missing first sample gets up to 40 ms to arrive. A later cumulative sample can settle any outstanding difference in memory. Cancellation with unconfirmed usage produces a warning.

On hosts supporting `usage_measurements`, each successful native MCP request carries one status in the executor response or stream close callback. CPA prefixes the name with `cpa-agy-relay:`. These measurements stay out of client response bodies and SSE events.

| Measurement | Meaning |
| --- | --- |
| `mcp.reported` | The request reports a confirmed increase in token counts. |
| `mcp.continuation` | A previous handoff already accounted for this generation. With live usage, the CLI hook steps must be consecutive and match the approved calls. |
| `mcp.pending` | Usage or evidence of a continuation is missing or inconsistent. A dashboard showing only tokens may display zero. |

`mcp.builtin_denied` counts blocked non-client tools. The hook suggests using the matching client function. It sends only the step, call ID and tool name to the authenticated local bridge. Timing measurements cover request preparation (`mcp.prepare_ms`), claiming the pending call (`mcp.resume_ms`), writing the result (`mcp.write_ms`), waiting for the next tool or final answer (`mcp.wait_ms`) and finishing the response (`mcp.emit_ms`). When a write timestamp is unavailable, the wait includes the write. `mcp.first_frame_ms` measures time to the first successful stream callback, including a possible keepalive, and overlaps the other stages.

AGY 1.5.31 delivered ordinary MCP calls one at a time even with `parallel_tool_calls=true`. The relay forwards those calls immediately. The following optional macOS or Linux probe uses system Python 3, a temporary home, a dummy key and a loopback model. Only the probe holds the first result for 1.2 seconds.

```sh
make mcp-relay
AGY_MCP_PROBE_BIN="$(command -v agy)" go test -tags 'mcp_embed mcp_probe' -run '^TestMCP(Batch|Page)Delivery$' -count=1 -v -timeout 90s ./internal/agy
```

### Large catalogs and optional batches

After applying `tool_choice` and client tool discovery, AgyRelay measures the serialized native list, including the local result reader, against a 54,000-byte budget. Each tier uses the same private MCP bridge.

1. **Full** keeps the original definitions in MCP.
2. **Compact** moves top-level descriptions to a reference map in context. Names and parameter schemas stay in MCP.
3. **Wrapped** supplies the full catalog in context and exposes a single entry point for client actions. This is `relay_call` for single actions or `relay_batch` when batching is enabled. Both validate each name and argument object against the filtered original catalog before returning any calls. External schema references are disabled.

Enable `mcp_batch: true` under `plugins.configs.cpa-agy-relay`. The client must explicitly enable parallel calls and leave tool selection open. A forced tool remains a single call. In the full and compact tiers, the additional `relay_batch` function is omitted on a name collision or budget overflow. The wrapped tier uses a unique name on collision. Requests that depend on earlier results and tool discovery must run separately. The model chooses when to batch. Serial calls can still produce zero-usage continuations.

Each child retains its own Responses call ID and client approval. Return all outputs together, in any order, including denials and errors. The relay pairs them in memory and claims the entire set once. Invalid, partial, expired or repeated sets return HTTP 409. One `mcp_result_timeout` covers the set. Disconnects during delivery, cancellation and timeouts invalidate the whole batch.

The first request records `mcp.catalog_full`, `mcp.catalog_compact` or `mcp.catalog_wrapped`. On tool handoffs, `mcp.batch_offered` counts responses where batching was available, `mcp.batch_used` counts responses containing a batch of at least two calls, and `mcp.batch_calls` counts their children. The handoff ratio is distinct from the fraction of tasks that use batching.

For an optional real-model canary, set `AGY_CANARY_BIN` and `AGY_CANARY_HOME` to absolute paths and `AGY_CANARY_MODEL` to an available native model ID. This consumes provider quota. The fixture client performs in-memory lookups only.

```sh
make mcp-relay
AGY_LIVE_CANARY=1 go test -tags 'mcp_embed integration' -run '^TestMCPUpstreamCanary$' -count=1 -timeout 9m -v ./internal/agy
```

When agy calls a tool, CPA returns a client tool call with a unique ID. Send the result with that ID through the usual Responses or Chat Completions API. The client executes the tool under its own permissions. The server keeps the original agy prompt open for the result. A chain can call several tools in succession. Each handoff waits up to `mcp_result_timeout` (default 5 minutes) for approval, execution and any client context compaction. The entire chain stays within `request_timeout`.

If compaction drops the original call ID, a summary cannot resume that pending call. The relay never guesses which pending action a summary describes. Expired and already answered calls return HTTP 409. A changed tool catalog can be replayed from the supplied transcript. When the answer finishes, the dedicated process exits. A new tool-enabled user turn pays its startup cost again.

### Native MCP concurrency and account isolation

The default limit is four live chains per plugin process. For example, set `mcp_max_concurrent: 4` and `mcp_max_concurrent_per_account: 3` to prevent a single account from occupying all four slots. Credentials pointing to the same physical HOME share a login and a limit. This includes symlinks and the process HOME. The plugin warns once per changed duplicate count using a short fingerprint and leaves credentials intact. Give independent logins separate directories.

A new chain reserves a slot before claiming reusable history and keeps it through client approval until the worker exits. Result handoffs and catalog replacements retain the existing slot. Lowering limits leaves active chains running. Counters live in memory within each plugin process.

With a per-account limit, CPA hosts supporting `ExcludeCandidates` can skip busy homes for new tool requests using their usual selection policy. Bound sessions and pending tools keep their owner. The executor rechecks capacity and returns HTTP 503 with code `request_scoped` and a message starting with `mcp_busy` when full. This keeps CPA from retrying on another credential or cooling an account. Retry with the same history after a slot opens.

### Large tool results and conversation reuse

AGY 1.5.31 replaces text over 10,240 bytes with a preview and a server file path. Native MCP checks the joined UTF-8 text of each response, including separators and batch labels, before that happens. Larger responses get a head and tail preview plus a random result ID. The model can request missing ranges from `relay_read_result` with `result_id`, byte `offset` and an optional `limit` of 4 to 8,192 bytes. Follow `next_offset` until `eof=true`. Media stays separate. The reader uses a different name on collision and cannot execute a client tool, open files, or satisfy a required client call.

Each live bridge holds up to 8 MiB of result text in memory. IDs expire after five minutes or at turn end. New entries evict the oldest first. A single result above the cap gets an explicit truncation notice and no reader ID. CPA receives `mcp.result_bytes`, `mcp.result_paged`, `mcp.result_truncated`, `mcp.result_evicted`, `mcp.result_page_reads` and `mcp.result_page_errors` when nonzero. The first counts text bytes, the next three count results and the last two count local reads. Page reads stay inside the MCP bridge.

For stateless follow-ups the new process can resume a completed CLI session and send only new user messages with current instructions. The plugin keeps up to 256 single-use session references, history fingerprints and page positions for 30 minutes. Reuse requires matching account, client credentials, model, instructions, tools, parallel call settings and submitted history. New page IDs are built from the matching text the client supplied again. A history miss, unsupported page reconstruction or missing CLI session falls back to a full prompt before generation. Explicit session IDs keep their existing semantics.

CPA receives `acp.history_reused` in messages. Valid ACP context samples supply `acp.context_used`, `acp.context_size` in tokens and `acp.context_usage_bps` in basis points (7,500 means 75%). These snapshots can decrease after compaction. They do not affect billing or trigger compaction. The loopback page probe checks the middle of a 128 KiB result and a subsequent session resume.

Run `make test` for the relay and two-request round-trip tests.

Go downloads the pinned JSON Schema validator when building the plugin.

## Contributing

Issues and pull requests are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) first. Security reports should follow [SECURITY.md](SECURITY.md).

## License

MIT. See [LICENSE](LICENSE).
