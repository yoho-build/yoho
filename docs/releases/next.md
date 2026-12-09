# next

## Upgrade notes

- **Gate (`yoho access install`):** No. The Gate follows the live Proxy kind when it deploys; it does not need a new binary for kamal-proxy Servers.
- **Gate settings (`yoho access secrets push`):** No. `settings.json` does not change shape.
- **Older Gate and new compose:** An older Gate ignores `proxy.kind` in a Member's request because Members cannot set Server-wide `proxy.*`. This Gate's deploy, plan, and rollback follow the live Proxy kind (`WithLiveKind`). A Member deploy on a Caddy Server needs this Gate; until then a kamal-proxy command against Caddy fails and asks for another deploy.
- **Running containers:** No container restarts because the CLI was upgraded. The next deploy does not recreate kamal-proxy: its argv and `yoho.proxy.config` hash are unchanged. Setting `proxy.kind: caddy` does not switch by itself; run `yoho proxy switch --kind caddy`.
- **Proxy:** The default image is still `basecamp/kamal-proxy:v0.10.5`. Caddy is opt-in (`proxy.kind: caddy`, image `caddy:2.11.9-alpine`).
- **No implicit Proxy recreate:** ADR 0024 applies to both kamal-proxy and Caddy: `deploy`, `apply`, and `rollback` keep an existing Proxy as-is unless `--force` is passed.

## Changes

- `proxy.kind` selects kamal-proxy (default) or Caddy. See ADR 0025.
- `yoho proxy switch --kind` and `yoho proxy route rm` operate on whichever kind is running.
- Releases record `proxy_routes` so a later kind switch can rebuild routes. Deploy once with this version before switching.
- Caddy refuses wildcard TLS, `max_response_body`, two on-demand allow targets, and TLS with `https_port: 0`.
