# Contributing

Contributions are welcome. The main constraint is architectural: this project should remain a wrapper around the **official `agy` CLI**, not become an unofficial Antigravity OAuth or private-API client.

## Before opening a pull request

1. Open an issue first for large behavioral changes.
2. Keep authentication inside `agy`; do not add code that reads, exports, forwards, or reuses Antigravity OAuth/session tokens.
3. Do not add calls to undocumented/private Antigravity service endpoints.
4. Preserve safe defaults. In particular, `--dangerously-skip-permissions` must remain opt-in.
5. Add or update tests for protocol parsing, request conversion, model discovery, and error handling.
6. Update README documentation when configuration or behavior changes.

## Development

The two build targets live under `cmd/`. The CPA shared-library entry point lives in `cmd/cpa-agy-relay/`. CPA registration, method dispatch, host callbacks and the management page live in `internal/plugin/`. The `internal/agy/` package runs the CLI, manages ACP and MCP sessions, and maintains the per-account model and quota caches. Its embedded relay executable is built from `cmd/mcp-relay/`.

Edit `internal/toolcall/` for tool-call parsing and name matching. Edit `internal/process/` for child-process management and login terminal support. Go tests live alongside the code they exercise.

Requirements:

- Go 1.23+
- a working C toolchain for `c-shared` builds
- Python 3 for the ABI smoke test

Run:

```bash
make fmt
make test
make smoke
```

Tests must not require a real Antigravity account. Keep unit and ABI tests deterministic and offline.

## Pull requests

Keep PRs focused. Explain:

- what problem is being solved;
- whether CLIProxyAPI ABI behavior changes;
- whether `agy` command-line arguments change;
- any security/permission impact;
- how the change was tested.

Do not commit generated `.so`, `.dylib`, `.dll`, or `.h` build outputs.

## Releasing and submitting to the CPA store

Pushing a tag such as `v0.1.0` runs the Release workflow. After it publishes the platform ZIPs and `checksums.txt`, a separate job opens a PR against the [official CPA registry](https://github.com/router-for-me/CLIProxyAPI-Plugins-Store) to add AgyRelay or sync its descriptions, homepage, and tags from `scripts/prepare_store_listing.py`. The store maintainers review and merge the PR. CPA discovers new plugin versions from GitHub Releases automatically.

Before the first submission, add a repository Actions secret named `PLUGIN_STORE_PR_TOKEN` under **Settings → Secrets and variables → Actions**. Use a GitHub personal access token (classic) with the `public_repo` scope from the account that should submit the PR. The job creates or reuses that account's public fork of the store. The release itself uses the repository's built-in token.

The listing job skips tags outside the store's dotted numeric format, a listing whose metadata is already up to date, or an open PR from the workflow's listing branch. If submission fails after the release is published, fix the reported cause and choose **Re-run failed jobs** on that run.

## Coding style

Use standard Go formatting and prefer the standard library unless a dependency clearly reduces complexity or risk. Protocol parsing should fail explicitly rather than silently dropping unsupported input.

## Compatibility

When adding support for a new `agy` capability, prefer documented flags and machine-readable output. If a behavior is version-dependent, feature-detect it or document the minimum supported CLI version instead of assuming every installation has it.
