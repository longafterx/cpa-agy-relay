# Security Policy & Execution Sandboxing

`cpa-agy-relay` is designed with strict security and process isolation standards for execution within the CLIProxyAPI host environment.

---

## 1. Architectural Purpose

`cpa-agy-relay` deliberately operates as an external CLI runner for Google's official Antigravity CLI (`agy`).

**Why this architecture is chosen:**
- **Zero Token Extraction**: The plugin strictly avoids reading, persisting, exporting, or managing Antigravity OAuth tokens, refresh tokens, or session credentials.
- **Official Client Isolation**: Authentication, session state, access tokens, and API protocol handshakes remain contained entirely inside the official `agy` binary and Google's designated user cache.
- **Full Parity**: Ensures users get identical model behavior, session management, and official account handling without exposing credentials to third-party proxies.

---

## 2. Process Lifecycle & Orphan Prevention

Spawning host processes requires rigorous lifecycle management to prevent process leaks and zombie processes. `cpa-agy-relay` enforces the following guarantees:

- **Dedicated Process Groups**: Every spawned `agy` execution is assigned to its own dedicated process group (`Setpgid: true` on POSIX/Unix systems; `CREATE_NEW_PROCESS_GROUP` on Windows).
- **ACP turn cancellation**: A timeout or rejected stream update cancels the active turn. A resident agy process can serve additional sessions until the plugin retires it.
- **Central Process Registry**: Every active command is tracked in a thread-safe registry. When the plugin is unloaded or CLIProxyAPI shuts down (`cliproxyPluginShutdown`), all registered process trees across the host are immediately and completely reaped.
- **Pipe Drain Deadlock Prevention**: Commands enforce a strict `WaitDelay` to guarantee that abandoned I/O pipes cannot cause process hangs.

---

## 3. Command-Path & Binary Validation

To prevent command injection, binary substitution, or PATH manipulation attacks:

- **Strict Binary Allowlist**: The `binary_path` setting strictly requires the executable base name to be `agy` or `antigravity` (or `.exe`). Any attempt to configure arbitrary executables (e.g. `/bin/sh`, `curl`, `cmd.exe`, `powershell.exe`) is rejected at configuration parsing time.
- **Metacharacter Rejection**: Paths containing shell metacharacters (`;`, `&`, `|`, `$`, `` ` ``, `<`, `>`, `\n`, `\r`) are rejected unconditionally.
- **No Intermediate Shell**: Commands are executed directly via `exec.CommandContext` without invoking an intermediate shell interpreter (`sh -c` or `cmd.exe /c`), preventing argument or shell injection vulnerabilities.
- **Stdin Streaming**: User prompts and chat history payloads are passed exclusively via standard input (`stdin`), never via command-line arguments, preventing exposure in process listings (`ps`) and bypassing OS `ARG_MAX` length constraints.

---

## 4. Filesystem & Working Directory Guardrails

- **Canonical Path Resolution**: Configured working directories (`workdir`) are cleaned and resolved to absolute paths (`filepath.Clean` and `filepath.Abs`) to prevent directory traversal (`../`).
- **Directory Verification**: The resolved path is verified to exist and be a valid directory before execution.
- **ACP attachments**: Images travel as ACP image blocks. File-backed media use a bounded cache with per-request references.
- Give each independent login its own AGY home. Credential files resolving to the same HOME share CLI state and MCP capacity. The plugin warns on duplicate enabled homes and retains both credentials.

---

## 5. Sandboxing & Permission Model

- Forwarded ACP sessions use private working directories, disable default customizations and ignore the legacy `dangerously_skip_permissions` switch. The plugin checks the pre-tool hook configuration before sending prompts. Prompt mode denies native tools. MCP permissions are limited to the active client catalog.
- The optional batch wrapper validates the filtered tool names and argument schemas before delivery. Only the client executes actions. Batch IDs expire together and can be claimed once by the originating account and client.
- The bridge-local result reader accepts only a random handle and byte range. It cannot access paths, URLs or another bridge. It is excluded from client dispatch and batch targets. Handles expire after five minutes or at turn end. Only an exact history match can issue new handles from resubmitted text. The history index holds fingerprints, session references and message positions in memory.
- Hook enforcement depends on the CLI. Use a least-privileged service account and restrict access to the host.
- **Sandbox Mode**: When `sandbox: true` is configured in `config.yaml`, the `--sandbox` flag is passed to `agy`, enforcing strict workspace boundaries on internal tool execution.

---

## Reporting Vulnerabilities

If you discover a potential security issue in this plugin, please report it via private GitHub Security Advisories on [longafterx/cpa-agy-relay](https://github.com/longafterx/cpa-agy-relay/security/advisories/new) or by opening an issue on the repository.
