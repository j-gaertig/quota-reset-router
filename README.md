# Codex Quota Router for CLIProxyAPI v8

Use one Codex account at a time instead of rotating accounts on every request.
The router prefers the account whose weekly or monthly quota resets first.

Requires CLIProxyAPI v8 with plugin schema 13. Tested with v8.1.23.

## Install

1. Open **Third-party Plugin Sources** in CLIProxyAPI.
2. Add this registry URL:

   ```text
   https://raw.githubusercontent.com/j-gaertig/quota-reset-router/main/registry.json
   ```

3. Install and enable **Quota Reset Router (j-gaertig)**.

## Enable routing

The default mode is `shadow`. The plugin records which account it would
choose, but CLIProxyAPI still handles routing.

To let the plugin choose accounts, set this in the plugin's settings:

```yaml
mode: active
```

## How it picks an account

- Higher account priority wins. At equal priority, the earliest reset wins.
- The router skips disabled accounts and accounts with exhausted, missing or stale quota data.
- If no account qualifies, CLIProxyAPI uses its built-in routing.

The plugin checks quotas in the background every 5 minutes by default.
It ignores data older than 10 minutes. Picking an account never triggers a quota check.
