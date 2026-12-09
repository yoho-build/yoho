# Migrating from Kamal

| Kamal | Yoho |
|---|---|
| `config/deploy.yml` | `yoho.yml` + `x-yoho` in `compose.yaml` |
| `-d dest`, `deploy.<dest>.yml` | `destinations:`, `-d dest` |
| roles | `destinations.<name>.roles` ([Roles](roles.md)) |
| host tags (`hosts: [{1.2.3.4: [eu]}]`) and `env.tags` | `servers.<name>.tags` and `x-yoho.tags.<tag>.env`; a Server name also works as a tag ([Per-Server tags](configuration.md#per-server-tags)) |
| accessories | Services with `x-yoho.stateful: true` |
| `.kamal/secrets` | `.yoho/secrets` (same dotenv and `$(...)`) |
| `env.secret` | `x-yoho.secrets` (`NAME:KEY` aliases) |
| `env.clear` | compose `environment:` |
| kamal-proxy | kamal-proxy (`x-yoho.proxy`) |
| `.kamal/hooks` | `.yoho/hooks` (same names and order, `KAMAL_*` becomes `YOHO_*`; see [Hooks](hooks.md)) |
| `kamal proxy reboot` | `yoho proxy boot` (runs `pre-proxy-reboot` / `post-proxy-reboot` per Server) |
| `KAMAL_VERSION` in containers | `YOHO_VERSION` (plus `YOHO_APP`, `YOHO_DESTINATION`, `YOHO_SERVER`, `YOHO_SERVICE`) |

## Steps

1. Express roles and accessories as Services in `compose.yaml`; databases get `stateful: true`.
2. `yoho init`; set `app`, `servers.primary.ssh`, `destinations`. Map `builder.arch` to `builder.platforms`, `builder.remote` to `builder.location: remote`.
3. Proxy: `proxy.host` to `x-yoho.proxy.hosts`, `app_port` to `port`, `healthcheck.path` to `health_path`, `ssl` to `tls`, `response_timeout` to `response_timeout`, `buffering` to `buffering` (same keys). See [Proxy differences](#proxy-differences).
4. Move `.kamal/secrets` to `.yoho/secrets`; list needed keys in `x-yoho.secrets`.
5. Copy hooks and rename `KAMAL_*` variables (`KAMAL_HOSTS` becomes `YOHO_HOSTS`, and so on). Differences:
   - `YOHO_HOSTS` is `host[:port]` from each Server's ssh target, without the user.
   - `KAMAL_ROLE` / `KAMAL_ROLES` have no equivalent (no roles yet).
   - `YOHO_LOCK` (`true` / `false`) says whether the hook runs under the Destination lock.
   - `rollback` runs `pre-connect`, `pre-deploy`, `pre-app-boot`, `post-app-boot` and `post-deploy` with `YOHO_COMMAND=rollback`, like Kamal.
   - `pre-proxy-reboot` / `post-proxy-reboot` also run when a deploy recreates a Proxy whose configuration changed.
   - `docker-setup` is not run yet.
   - `yoho init` writes `*.sample` hooks you can start from.
6. `yoho config check`, then deploy. Keep Kamal's proxy stopped or on other ports until Yoho is healthy; reuse accessory volumes after a dump.

## Proxy differences

Both use kamal-proxy by default (Caddy is opt-in with `proxy.kind: caddy`; it is not what a Kamal migration gets), but the defaults are not the same:

- **Buffering is off in Yoho.** Kamal turns on request and response buffering by default; Yoho keeps the kamal-proxy default (off). To keep Kamal's behavior, set `x-yoho.proxy.buffering: {requests: true, responses: true}`. For video, Server-Sent Events and large downloads, keep `responses: false`.
- **`response_timeout` counts to the response headers only.** The default is 30s. A slower first response gets HTTP 504. A body that streams after its headers is not cut off.
- **No Docker healthcheck is needed for `FROM scratch` images under the compose runtime.** `yoho config check` warns, but the Proxy still probes `health_path`. The Swarm runtime requires a healthcheck.

## Gotchas

- **Secrets are files by default.** Kamal puts `env.secret` in the environment. Yoho mounts each secret at `/run/secrets/<NAME>`. If the app reads `os.Getenv`, set `x-yoho.secrets_as_env: true`, or the container fails at start.
- **Per-Destination values go in an overlay.** Values that change per Destination, such as a public base URL or a cache size, go in `compose.<destination>.yaml`, or per Server in `x-yoho.tags.<tag>.env`.
- **Overlay lists append.** In `compose.<destination>.yaml`, `x-yoho.proxy.hosts` and `path_prefixes` add to the base list. Use `!override` to replace it, or each Destination's Proxy also requests certificates for the other Destinations' hostnames, and those requests fail.
- **Ports 80 and 443.** Kamal's `kamal-proxy` container and `yoho-proxy` cannot both hold them. Cutover: first deploy with Yoho on other ports (`proxy.http_port`, `proxy.https_port`) and check the containers with `yoho app ps` (Let's Encrypt needs port 80, so `tls` routes get no certificate yet). Then stop Kamal's proxy (`kamal proxy stop`), set the ports back to 80/443 and run `yoho proxy boot` (or `yoho deploy --force`) to recreate `yoho-proxy` on the new ports (an ordinary `yoho deploy` keeps an existing Proxy's ports unchanged). Certificates are issued again, so traffic stops for a short time. Rollback: `docker stop yoho-proxy`, then `kamal proxy boot`.
- **SSH keys.** Kamal's `ssh.keys` and `keys_only` have no Yoho key yet. Yoho uses system `ssh`, so put `IdentityFile` and `IdentitiesOnly yes` in `~/.ssh/config` for the Server.
- **Non-root deploy user.** If `servers.<name>.ssh` is not root, run `yoho setup` first, or make sure that user owns `/var/lib/yoho`.

The agent skill (`yoho skill install`) includes a longer guide an AI agent can follow.
