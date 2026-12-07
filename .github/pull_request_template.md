<!-- agy-summary:start -->
<!-- GitHub Actions will insert the Chinese and English highlights here. -->
<!-- agy-summary:end -->

<!-- 在此补充背景或升级说明。Add context or migration notes here. -->

## Testing

- [ ] `make fmt`
- [ ] `make test`
- [ ] `make build`
- [ ] ABI smoke test, when ABI/executor behavior changed

## Architecture / security

- [ ] Authentication remains inside the official `agy` CLI.
- [ ] No Antigravity OAuth/session tokens are read, exported, or proxied.
- [ ] No undocumented/private Antigravity endpoints are called.
- [ ] Permission-impacting changes are documented and preserve safe defaults.
- [ ] README/configuration documentation is updated where needed.
