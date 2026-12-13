# quota-reset-router

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) scheduler plugin for Codex and Claude OAuth accounts. It uses the account whose **long quota window resets soonest** rather than distributing requests round-robin. With the same candidates, priorities and reset order, successive requests go to the same account.

This is [j-gaertig's fork](https://github.com/j-gaertig/quota-reset-router) of [Shreyash's original plugin](https://github.com/WebDevCaptain/quota-reset-router), under the [MIT license](LICENSE).

> Not affiliated with or endorsed by Anthropic, OpenAI, or CLIProxyAPI. Check each provider's terms before routing subscription credentials through a proxy.

## Selection rules

- Claude and Codex pools are ranked independently. Requests spanning multiple providers are left to CLIProxyAPI.
- **Rank:** highest credential `priority`, then earliest long reset, then credential ID. A short reset never wins a tie.
- **Codex:** respect `allowed: false`, `limit_reached: true` and exhausted windows. If both a weekly and a monthly window exist, both must have capacity. The earlier reset determines rank.
- **Claude:** skip exhausted five-hour, weekly and applicable Sonnet or Opus windows.
- Only candidates offered by CLIProxyAPI are considered, so its model eligibility, cooldowns, and retries still apply.

Example: account A (weekly reset in 20 hours) is chosen over account B (weekly reset in 4 days), even if B's five-hour window resets in 2 hours. If A is exhausted, B is chosen.

## Quota polling

- Routing reads the in-memory cache only. A background worker checks the roster every 30 seconds between refreshes and runs up to four quota requests at once. Calls to the native host remain serial. If CLIProxyAPI starts with an empty roster, discovery retries after 1, 2, 4, 8 and 16 seconds before settling on 30 seconds.
- Each account refreshes every `poll_interval` (default 5 minutes) or about five seconds after a reported reset, whichever comes first. A passed reset does not make an account usable until a fresh response confirms it.
- Failed polls back off from 1 to 16 minutes per account. HTTP 429 and 503 can extend this via `Retry-After` (up to one hour).
- Read-only `GET` requests to:
  - `https://api.anthropic.com/api/oauth/usage`
  - `https://chatgpt.com/backend-api/wham/usage`
- No model requests, token refreshes, or credential writes.

## Fallback

The plugin skips individual accounts when it cannot trust their quota:

- before the first successful quota refresh
- after a credential change, a failed credential read or an HTTP 401 or 403 from the quota endpoint
- when the cache reaches `max_age` (transient quota endpoint errors keep the last good data until then)

If no usable account remains, CLIProxyAPI's configured strategy takes over. This is not a hard quota block. Quota can change between polls, and a newly eligible account can take precedence on the next request.

## Requirements

- CLIProxyAPI with native plugins enabled. Tested on Linux amd64 with v8.1.23 and v7.3.15. The plugin deliberately uses the v7 SDK contract (ABI 1, schema 6), which both hosts accept. Do not use a `no-plugin` build.
- Linux amd64 or arm64 (glibc 2.34 or newer), macOS 12 or newer on Apple silicon or Intel, or Windows amd64.
- The Intel macOS build uses a patched Go toolchain. See [Intel Macs](#intel-macs).
- Direct network access to both quota endpoints. Credentials with `proxy_url` or `base_url` are skipped. Quota polling ignores CLIProxyAPI's `proxy-url` and proxy environment variables.

## Install

### Plugin store

In CPAMC, open **Config Panel > Advanced & Experimental > Plugins**. Add this URL under **Third-party Plugin Sources** (`plugins.store-sources`) and save:

```text
https://raw.githubusercontent.com/j-gaertig/quota-reset-router/main/registry.json
```

Open **Plugins**, refresh the store and install **Quota Reset Router (j-gaertig)**. No auth rule is needed. The store resolves versions from this fork's latest published GitHub release and verifies the platform archive against `checksums.txt`. The registry version is a display fallback, not a version pin.

This fork uses `quota-reset-router-jg` so it does not conflict with the official store's `quota-reset-router`. If switching, copy your settings to the new ID and disable the original scheduler before activating this one. Start in `shadow` mode and check the status endpoint before switching to `active`.

### Manual installation

1. Build from this checkout with `make build zip TARGET=linux_amd64` (adjust `TARGET` for your system). The archive is in `dist/release/`. For a [published fork release](https://github.com/j-gaertig/quota-reset-router/releases), verify `checksums.txt` and the build provenance with `gh attestation verify <zip> --repo j-gaertig/quota-reset-router`. Upstream binaries do not include this fork's changes.
2. Extract `quota-reset-router-jg.so` (Linux), `quota-reset-router-jg.dylib` (macOS), or `quota-reset-router-jg.dll` (Windows) into CLIProxyAPI's plugin directory (`plugins.dir`) as a regular file. Symlinks are not loaded.
3. Merge into `config.yaml`:

   ```yaml
   plugins:
     enabled: true
     dir: plugins
     configs:
       quota-reset-router-jg:
         enabled: true
         priority: 10
         mode: shadow
   ```

4. Restart CLIProxyAPI.
5. Review the status endpoint. When the proposed choices are correct, switch `mode` to `active`.

`priority` orders plugins, not accounts. CLIProxyAPI consults only the highest-priority scheduler plugin.

## Configuration

| Key | Default | Allowed | Purpose |
|---|---|---|---|
| `mode` | `shadow` | `shadow`, `active` | `shadow` records proposed choices only. `active` routes requests. |
| `poll_interval` | `5m` | `1m` to `1h` | Quota refresh interval. |
| `max_age` | `10m` | `poll_interval` to `1h` | Maximum age of cached quota. |
| `request_timeout` | `10s` | `1s` to `30s` | Timeout per quota request. |

Change settings without restarting the proxy. A mode-only change keeps cached quota, retry delays and counters. Timing changes restart the worker with an empty cache.

```text
PATCH /v0/management/plugins/quota-reset-router-jg/config
{"mode": "active"}
```

## Status

```text
GET /v0/management/plugins/quota-reset-router-jg/status
```

Requires Management API authentication. Returns the version, mode, selection policy, per-account quota snapshots, refresh errors, the last decision, and routing counters. Credential IDs are included (often file names containing email addresses). OAuth tokens are not. For Codex, `seven_day` is the ranking window and `other_long` is the second long window, when present. `blocked: true` means the provider reported a limit.

## Disable or upgrade

- **Disable** without a restart. CLIProxyAPI's configured routing resumes after it reloads the configuration:

  ```text
  PATCH /v0/management/plugins/quota-reset-router-jg/enabled
  {"enabled": false}
  ```

- **Upgrade:** use the store's update action. For manual installations, stop CLIProxyAPI, replace the plugin file and start CLIProxyAPI.

## Limitations

- Native plugins run inside the CLIProxyAPI process with access to its credentials and traffic. Expected errors fall back to CLIProxyAPI routing; a native crash can still affect the proxy.
- When the plugin selects an account, CLIProxyAPI's built-in strategy, including session affinity, is not used for that request.
- CLIProxyAPIHome dispatch does not consult plugin schedulers.
- The quota endpoints are not stable public APIs. Unrecognized responses trigger fallback.

## Development

Build and test targets take `TARGET`: `linux_amd64` (default), `linux_arm64`, `darwin_amd64`, `darwin_arm64`, or `windows_amd64`.

- Linux and Windows builds, `linux-test`, `native-test`, and Linux `host-test` run in a pinned Docker image.
- macOS builds need a macOS host with Go 1.21+ and the Xcode Command Line Tools. Go 1.26.12 is downloaded automatically.
- `darwin_amd64` first builds the patched toolchain into `dist/_go-tls` (about a minute, once per checkout), then uses it for `make test` and `make build`.
- `make test` needs Go 1.26+ and a C toolchain.

```sh
make test         # gofmt, go vet, and unit tests with the race detector
make linux-test   # same, in the pinned Linux container
make build        # writes dist/<target>/quota-reset-router-jg.<so|dylib|dll>
make native-test  # Linux only: loads the library through the plugin C ABI
make host-test    # Linux, or macOS CI: runs the official CLIProxyAPI release with the library
make host-test CPA_VERSION=7.3.15  # compatibility check
make host-test SOAK_SECONDS=60    # mixed Codex and Claude traffic under GC pressure
make zip          # writes dist/release/quota-reset-router-jg_<version>_<target>.zip
make load-test    # loads the zip into the official CLIProxyAPI; TARGET must match this machine
```

- `host-test` and `load-test` default to CLIProxyAPI v8.1.23. The Makefile pins the release checksum manifests and caches each version separately.
- `host-test` sends synthetic `/v1/responses` and `/v1/messages` requests through the official executable. It checks repeated and concurrent selections, account exhaustion, reset rollover, quota outage, 429 retries and hot disable. A local Go TLS frontend supports the HTTP/2 transport required by v7 Codex.
- `native-test` and `host-test` run with networking disabled, local TLS fixtures, and synthetic credentials. On macOS, `host-test` instead needs the quota hosts pinned to 127.0.0.1 and the fixture certificate trusted in the System keychain, which CI sets up; `SOAK_SECONDS` adds a soak under GC pressure.
- `load-test` starts CLIProxyAPI without credentials, so the plugin makes no network requests.
- CI builds every target and loads each zip into the official CLIProxyAPI on its own platform.
- `make clean` removes build output.

### Intel Macs

Stock Go on macOS amd64 keeps each thread's current goroutine in one fixed thread-local slot, slot 6, which Apple reserves for Go. Every Go runtime in a process uses that slot. CLIProxyAPI is itself a Go program, so a plugin built with stock Go runs on CLIProxyAPI's goroutines and heap, and CLIProxyAPI v7.3.15 crashes at startup (`fatal error: addspecial on invalid pointer`; CLIProxyAPI's own Go scheduler example fails with `unknown caller pc`). Linux, Windows, and Apple silicon give each runtime its own slot, so they are unaffected.

The `darwin_amd64` library is built with Go 1.26.12 plus [`scripts/go-tls-slot.patch`](scripts/go-tls-slot.patch). The patch changes two constants so the plugin's runtime uses slot 11, which Apple also reserves and leaves unused. CLIProxyAPI keeps slot 6. The toolchain is built from the checksum-verified upstream source, and the build fails if any goroutine access in the library still uses slot 6.

## Release

Each release contains `checksums.txt` and one `quota-reset-router-jg_<version>_<os>_<arch>.zip` per target, holding the plugin, `LICENSE`, and `THIRD_PARTY_NOTICES.md`.

1. Set `pluginVersion` in `config.go` and `version` in `registry.json` to the same value and merge to `main`.
2. Push the tag `v<version>`. CI builds and tests every target, attests build provenance, and creates a draft release with the assets.
3. Review the draft and publish it.

`make release-assets` builds the same set locally on a macOS host with Docker.

## Third-party notices

Binary releases link the CLIProxyAPI plugin SDK (MIT), `gopkg.in/yaml.v3` (MIT and Apache-2.0), and the Go standard library (BSD-3-Clause; patched on `darwin_amd64`). Windows builds also statically link parts of the MinGW-w64 runtime. See [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
