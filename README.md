# Subscription Sharing for CLIProxyAPI

`cpa-subscription-sharing` is a native CLIProxyAPI v8 plugin. It sends each client key to its own upstream connections first. A key can borrow shared Claude connections only while the keys that don't own a connection stay under that connection's limits. It runs on stock CLIProxyAPI v8 and stock Oh My CPA. It needs no forks.

## How routing works

A key with no policy uses CPA's built-in scheduler. A scoped key has two ordered lists of `auth_index` values:

- **Primary connections** belong to the key and are always eligible. They can be OAuth credentials or API-key connections from CPA's `api-keys` config, such as a Claude API key or an OpenAI-compatible provider.
- **Shared Claude connections** are Claude OAuth credentials only, because borrowing is gated on a subscription's 5-hour and weekly quota. They are eligible only while the latest quota reading passes every check. The reading must be less than 15 minutes old. Both windows must still be open. All percentages must be valid. Traffic from non-owners must be below the connection's limits.

The plugin picks the first eligible connection that CPA offers as a candidate. If none is eligible, the request fails with `503 scoped_connection_unavailable`. A pinned auth (`pinned_auth_id`) is honoured only when it is eligible.

The default limits for non-owners are 50% of the 5-hour window and 25% of the weekly window. A key owns a connection when the connection is in its primary list. The share used by non-owners is the window's used percentage multiplied by their share of the window's request cost.

A scoped key's `/v1/models` and `/v1/models/{id}` responses list only the models its primary and shared connections serve. Unscoped keys see the full list.

The plugin never stores raw client keys. Policies and usage records use CPA's `caller_scope` digest, `sha256("cli-proxy-api:caller-scope:v1\0" + key)`.

## Install

### From the plugin store

Add the registry to CPA's `config.yaml`, then install **Subscription Sharing** from the CPA panel or from OMC under **Plugins**:

```yaml
plugins:
  enabled: true
  store-sources:
    - https://raw.githubusercontent.com/omc-community/omc-plugins/main/community.json
```

Until the plugin is listed there, use this repository's [`registry.json`](registry.json) as a store source.

### Manually

1. Download `cpa-subscription-sharing_<version>_<os>_<arch>.zip` from the releases page.
2. Extract `cpa-subscription-sharing.so` (Linux) or `cpa-subscription-sharing.dylib` (macOS) into the directory set by `plugins.dir`.
3. Restart CPA.

## Configure

Scalar settings go under `plugins.configs.cpa-subscription-sharing`. OMC's plugin page shows them as typed fields.

```yaml
plugins:
  configs:
    cpa-subscription-sharing:
      enabled: true
      fail_closed_empty_caller_scope: true
      quota_refresh_interval_minutes: 5
      quota_max_age_minutes: 15
      data_dir: ""              # default: ~/.cli-proxy-api/plugin-data/cpa-subscription-sharing
      model_pricing:            # optional; USD per million tokens, matched by model-name substring
        claude-sonnet-4-6: {input: 3, output: 15, cache_read: 0.3, cache_write: 3.75}
```

The plugin keeps the routing table and per-connection limits in `data_dir/state.json`. Each change writes a new revision atomically. A write based on a stale revision is rejected with `409`. Usage history is stored in `data_dir/usage-YYYYMMDD.jsonl`, and files older than 8 days are deleted.

`fail_closed_empty_caller_scope` protects routes that select a credential without a client key, such as `/v1/realtime/*`. While at least one key is scoped, these routes return `503` for every caller. Set the option to `false` only if no scoped key may reach those routes.

## Use the console

Open **Subscription Sharing** in OMC's sidebar, or open `/v0/resource/plugins/cpa-subscription-sharing/console` directly. Inside OMC or the CPA management center, the page signs in with the management key the host already holds. Opened directly, it asks for the key.

- **Client keys** lists every key in CPA's `access.api-keys`, masked. Select **Connection routing** on a key to choose **All connections** or **Selected connections** and to order its primary and shared connections.
- **Shared connections** shows each Claude connection's 5-hour and weekly quota, the share used by non-owners, and the reset times. Use the sliders to change the limits. Select **Refresh quota** to read the quota now.

Inside OMC, an API-key connection reads as the provider that holds it, the same name OMC's provider list prints. A Claude API key has no name in CPA's config, so without that list the console falls back to the credential digest, such as `API key 535ebe24`.

Every connection carries its provider's name, read from CPA's own provider key. That covers each credential type CPA declares (Claude, Codex, Gemini, Gemini CLI, Gemini Interactions, Vertex, xAI, Meta, OpenAI, OpenAI-compatible, Antigravity, AI Studio, Copilot, Devin, Kimi) and any provider a plugin registers, which reads in title case (`some-plugin` becomes `Some Plugin`). `make test` reads the declared provider keys out of CPA's source, so a credential type added upstream fails the build instead of reaching the console unnamed.

The browser computes `caller_scope` hashes locally. Raw keys never reach the plugin's API.

## Management API

All routes require CPA's management key.

| Method | Path under `/v0/management/cpa-subscription-sharing` | Body |
| --- | --- | --- |
| `GET` | `/state` | |
| `PUT` | `/keys/policy` | `{revision, caller_scope, label, primary, shared}` |
| `DELETE` | `/keys/policy` | `{revision, caller_scope}` |
| `PUT` | `/connections/sharing` | `{revision, auth_index, others_five_hour, others_weekly}` |
| `POST` | `/quota/refresh` | `{auth_index}` |

## Reverse proxy

If OMC and CPA share one public host, send these CPA routes directly to CPA. `/v1/tunnel` is a WebSocket endpoint, so it needs the upgrade headers.

```nginx
location = /v1/tunnel {
    proxy_pass http://cpa:8317;
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
    proxy_read_timeout 1h;
}
location /muse-code/ {
    proxy_pass http://cpa:8317;
}
```

```caddy
handle /v1/tunnel {
    reverse_proxy cpa:8317
}
handle /muse-code/* {
    reverse_proxy cpa:8317
}
```

## Limits compared with the forks

A plugin can't change CPA's access layer or model router. A scoped key on a route that CPA starts without `caller_scope` gets `503`, not the fork's `403`. Model-router plugins still run for scoped keys. The scheduler then applies the key's policy to the credentials the router left.

## Build

```sh
make test                                   # page test, go vet, and go test, including the C ABI test
make package VERSION=0.1.0                  # build/ and dist/<id>_<version>_<os>_<arch>.zip
make package GOOS=linux GOARCH=arm64 CC=aarch64-linux-gnu-gcc
```

Builds target baseline CPUs: `GOAMD64=v1 -march=x86-64` and `GOARM64=v8.0 -march=armv8-a`. Pushing a `v*` tag runs `.github/workflows/release.yml`. The workflow builds Linux and macOS artifacts for amd64 and arm64 and publishes them with `checksums.txt`.
