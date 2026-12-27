# Configuration

Two places, by design:

- **Yoho file** (`yoho.yml`, `.yaml`, `.toml`, `.json`, `.jsonc`; format detected by content): where and how. Servers, Destinations, Builder, secrets, Proxy, Backups, setup.
- **`x-yoho`** on each compose Service: per-Service behavior.

Validate with `yoho config check`; print the resolved file with `yoho config show`; JSON Schema with `yoho schema` and `yoho schema --ext`. Add `# yaml-language-server: $schema=...` for editor completion.

## Yoho file

| Key | Description |
|---|---|
| `app` | Required. Lowercase letters, digits, dashes. Compose project is `yoho-<app>-<destination>`. |
| `compose` | Compose files relative to the Yoho file. Default `compose.yaml`, `compose.yml`, `docker-compose.yaml`, `docker-compose.yml`. |
| `servers.<name>.ssh` | Required. `[user@]host[:port]`; honors `~/.ssh/config`, agent, ProxyJump. |
| `servers.<name>.sudo` | Use `sudo -n` for privileged steps (setup, schedule install). |
| `servers.<name>.root` | State directory on the Server. Default `/var/lib/yoho`. |
| `servers.<name>.private_address`, `labels` | Private Roles/Swarm address and placement labels; mesh address takes precedence when enabled. |
| `servers.<name>.endpoint` | Mesh public `host[:port]`, defaults to SSH host and mesh port; `none` for NATed Servers. |
| `servers.<name>.tags` | Tags that select per-Server environment from `x-yoho.tags`. See [Per-Server tags](#per-server-tags). |
| `network.mesh`, `network.subnet`, `network.port` | Opt-in [WireGuard mesh](mesh.md): `none` (default) or `wireguard`, `10.210.0.0/24`, UDP `51820`. |
| `destinations.<name>.servers` | Required. Exactly one for Compose without Roles; several with Roles or Swarm (first is the manager; all share one `root`). |
| `destinations.<name>.runtime` | `compose` (default) or `swarm`. Switching causes downtime. |
| `destinations.<name>.env` | Non-secret variables for compose interpolation (image tags, ports). |
| `destinations.<name>.proxy` | Overrides the top-level `proxy` for this Destination. |
| `destinations.<name>.subnet` | Optional IPv4 subnet (CIDR) for the App's compose `default` network, used when Docker's address pools are exhausted (`all predefined address pools have been fully subnetted`). A failed deploy prints a free `/24` found on the Server. Ignored when the compose file sets `ipam` for that network. Compose runtime only (rejected with `runtime: swarm`). Changing it on a deployed App is refused, because Docker would have to recreate the network. |
| `destinations.<name>.migrate` | One-shot cutover from Coolify, Dokploy or plain compose on this Destination: `from`, `stop`, `claim`, `tunnel`, `on_failure`. Compose runtime and operator access only. See [Migration cutover](#migration-cutover-migrate). |
| `destinations.<name>.app_dir` | Optional absolute directory on the Server for this Destination's App directory, outside `root`. See [App directory](#app-directory-app_dir). |
| `destinations.<name>.lock_ttl` | Optional override of top-level `lock_ttl` for this Destination (Go duration `30s`–`24h`, or `"0"` to disable automatic expiry). Inherited by preview Destinations created from this template. |
| `builder.location` | `local` (default), `remote` (dedicated build Server), `server` (build on the Destination's Server). |
| `builder.engine` | `auto` (Apple `container` on Apple silicon if installed, else Docker), `docker`, `container`. |
| `builder.remote` | SSH target; required when `location: remote`. |
| `builder.direct` | `location: remote`: `auto` (default) streams images from the Builder to the Servers when the Builder can ssh to each one, else ships through this machine; `true` requires it; `false` never. See [Remote builds](builds.md#remote-builds). |
| `builder.platforms` | e.g. `[linux/amd64]`. Default: the Server's architecture. |
| `builder.secrets` | Keys passed to buildx as `--secret id=KEY,env=KEY`. |
| `builder.exclude` | Extra rsync exclude patterns for `location: server`, relative to the transfer root. See [Server builds](builds.md#server-builds). |
| `builder.gitignore` | `location: server`: skip git-ignored paths (default `true`); `false` ships them. |
| `transport.mode` | `auto` (pussh, then save/load, then registry), `pussh`, `load`, `registry`. |
| `registry` | Optional: `server`, `username`, `password_secret`, `prefix` (Yoho-built images become `<prefix>/<app>-<destination>-<service>:<version>`, so Destinations that share a Server never share a tag). |
| `secrets.providers.<n>` | `type`: `op`, `bw`, `bws`, `command`; `command` (argv, reference appended); `account`. |
| `secrets.nonempty` | Opt-in list of locally resolved source keys that must exist and not equal `""`; duplicates/invalid names fail. Whitespace is valid; Server-generated keys are unsupported. See [Secrets](secrets.md#requiring-nonempty-values-opt-in). |
| `secrets.values.<KEY>` | `provider`, `ref`, optional `destinations`. |
| `proxy.kind` | `kamal-proxy` (default) or `caddy`. **`caddy` is experimental**: every command that loads it prints a warning, and it refuses (changing nothing) when it cannot prove which Caddy generation serves; see Known risks in ADR 0025. The image name must match the kind (`kamal-proxy` or `caddy`). Caddy refuses wildcard TLS, `max_response_body`, `read_header_timeout`/`idle_timeout`/`request_body_timeout`, two on-demand allow targets, and TLS when `https_port` is 0. Switch a running Server with `yoho proxy switch --kind` (experimental; it warns on use). The switch reads kamal-proxy's own `kamal-proxy.state` (the pinned v0.10.5 format; an unknown format is refused) or Caddy's current generation, and runs on the Server under one lock. `--resume` and `--abort` finish or roll back a crashed switch. `--dry-run` only inspects. |
| `proxy.image` | Proxy image. Default `basecamp/kamal-proxy:v0.10.5`, or `caddy:2.11.9-alpine` when `kind` is `caddy`. Set a tag to adopt another version; `yoho deploy`/`apply`/`rollback` keep a running Proxy as-is unless `--force` is passed. Use `yoho proxy upgrade` (or `yoho proxy boot`) to apply changes. See [Upgrading the Proxy](zero-downtime.md#upgrading-the-proxy). |
| `proxy.http_port`, `https_port` | Published host ports; default 80/443; `0` disables publishing. |
| `proxy.bind` | Bind address, e.g. `127.0.0.1`. |
| `proxy.read_header_timeout`, `proxy.idle_timeout`, `proxy.request_body_timeout` | Go durations passed to `kamal-proxy run` (`--read-header-timeout`, `--idle-timeout`, `--request-body-timeout`), or `"0"` to disable; defaults are `10s` / `60s` / `60s` in kamal-proxy v0.10.2+. Raise `proxy.idle_timeout` above an upstream load balancer's idle timeout (e.g. `120s` behind AWS ALB's 60s default) to avoid keep-alive 502s. |
| `proxy.tunnel` | Managed Cloudflare Tunnel: `token_secret` (empty or `tunnel: {}` = Quick Tunnel), `image`, `replicas` (default 1), `api_token_secret` (a Cloudflare API token with Account > Cloudflare Tunnel > Edit for `yoho tunnel route` and the `yoho rollback` ingress warning; requires `token_secret`; default `migrate.tunnel.api_token_secret`). See [Cloudflare Tunnel](cloudflare-tunnel.md). |
| `backups.targets.<n>` | `type` (`restic` default, `archive`), `repository`, `format` (`tar.gz`, `zip`, `7z`), `password_secret`, `env_secrets`, `rclone_config_secret` (persistent rclone.conf for OAuth remotes such as OneDrive; rclone repositories only), `keep_last`, `keep_within` (e.g. `30d`; see [Retention](backups.md#retention)). |
| `backups.jobs.<n>` | `destination`, `services`, `target`, `schedule` (systemd `OnCalendar`; empty = on demand). |
| `setup` | `user` (default `yoho`), `authorized_keys` (unset: your `~/.ssh/*.pub`; `[]`: none), `packages`, `firewall`, `allow_ports`, `auto_updates`, `swap`, `timezone`. |
| `hooks.path` | Default `.yoho/hooks`. |
| `retain_releases` | Releases kept per Server for rollback. Default 5. |
| `lock_ttl` | Maximum lifetime of an automatic Destination lock on the Server clock before a dead run's lock expires (Go duration `30s`–`24h` such as `10m` or `20m`, or `"0"` to disable). Default `10m`. Manual locks, Backups/restores, Scheduled Jobs, `app start`, `db promote`, `service move`, teardown, Swarm, WireGuard mesh Destinations, cutovers, `tunnel route`, Registry/`pussh`/remote-or-server-Builder builds, commands with locked Hooks, and Gate locks are exempt. See [Locks](zero-downtime.md#locks). |

## Destinations

`production` is the default Destination. `-d` (or `--destination`) selects another; when `-d` is omitted, `YOHO_DESTINATION` is used.

Resolution order:

1. `-d`
2. `YOHO_DESTINATION`
3. `production`, when that Destination is defined
4. the only Destination
5. otherwise Yoho errors: several Destinations and `production` is not defined (`choose one with -d`)

An optional overlay next to the Yoho file, `yoho.<destination>.<ext>` (`yml`, `yaml`, `toml`, `json`, or `jsonc`), is deep-merged over the base before decoding. Maps merge recursively; scalars and lists replace. More than one overlay for the same Destination is an error. `yoho config show` prints the selected Destination and overlay path to stderr. The secrets file `.yoho/secrets.<destination>` is layered over `.yoho/secrets` the same way.

Compose files follow the same idea. After the base files are resolved, Yoho also loads `name.<destination>.ext` when it exists (`compose.yaml` and `compose.staging.yaml` for `-d staging`) and merges those overlays after them, with Compose's own rules: scalars (`image`, `x-yoho.proxy.port`) and `command`/`entrypoint` replace, maps merge, and most lists, including `x-yoho.proxy.hosts`, `x-yoho.proxy.path_prefixes`, `ports` and `volumes`, are appended. A staging overlay that lists `hosts: [staging.example.com]` therefore keeps the base file's hosts too, and its routes clash with production's on a shared Server. Replace a list with `!override`, or drop it with `!reset`:

```yaml
# compose.staging.yaml
services:
  web:
    x-yoho:
      proxy:
        hosts: !override [staging.example.com]
    ports: !reset []
```

### App directory (`app_dir`)

Each Destination keeps its Releases, secrets generations, generated secrets, `hmac.key`, Scheduled Job credentials and Server build source in its App directory, `<root>/apps/<app>/<destination>` by default. `app_dir` moves that directory somewhere else, for example to keep one directory per project on the Server:

```yaml
destinations:
  staging:
    servers: [small-deb]
    app_dir: /home/deb/apps/elpoca-engine
```

Nothing else changes: the compose project `yoho-<app>-<destination>`, volume names (volume data never moves), Proxy routes, Scheduled Job units and `<root>/backups`, `<root>/jobs`, `<root>/bin`, `<root>/proxy` stay where they are.

How it works: `<root>/apps/<app>/<destination>` stays the path Yoho uses everywhere (Release records, compiled compose files, image retention, `yoho schedule run`, Yoho output), and becomes a symlink to `app_dir`. Retained Releases keep working after a later move, because their compiled files name the canonical path. The "App directory" step of deploy, apply and rollback prints the physical directory.

Rules (checked by `yoho config check` and again on the Server):

- An absolute, clean path (no trailing slash, `//`, `.` or `..`) of letters, digits, `_`, `.`, `/` and `-`, not `/`.
- Outside the Server `root`: not equal to it, inside it, or containing it. The Server also compares the resolved physical paths, so a symlinked parent cannot sneak `app_dir` into `root`. A sibling such as `/home/deb/apps/elpoca-engine` next to `/home/deb/apps/yoho` is fine.
- No two Destinations sharing a Server may use the same or nested `app_dir`.
- The Destination name must match the App name pattern (`^[a-z0-9][a-z0-9-]*$`), and `root` must use the same safe characters.
- Every existing parent must be owned by root or the deploy user and not group- or other-writable (owned sticky directories such as `/tmp` are allowed as parents). Missing parents are created one at a time with mode 0700. `app_dir` itself must not be a symlink.
- `app_dir` must not exist yet, or be an empty directory. Yoho owns it completely and marks it with `.yoho-app.json` (`{"app","destination"}`). A non-empty directory without that marker (a git checkout, someone's files) or with another App's or Destination's marker is refused. Yoho writes the marker into default App directories too.
- The canonical symlink is trusted only when the deploy user owns it, it points at a clean absolute path that passes the parent rules, and that directory holds this App and Destination's marker. Otherwise every command refuses, including Backups.

**Changing `app_dir` moves the directory.** `yoho plan` shows `app_dir: <old> → <new>`, and `yoho apply` asks for confirmation like any other change. The move runs in `yoho deploy`, `yoho apply` (before the build step), `yoho rollback` and `yoho schedule install`, on every Server of the Destination. Setting `app_dir` on a deployed Destination moves the existing directory into it; changing it moves it again; removing it moves it back to `<root>/apps/<app>/<destination>`. It never starts empty and never copies. Running containers are not recreated: a same-filesystem rename keeps their bind mounts.

The move waits for nothing and refuses when the App directory is in use: a `lock/` directory (a deploy, rollback, Backup or Scheduled Job running, or a crashed one) or a `source.run-*` directory (a Server build). The refusal names the path; release a stale lock with `yoho lock release --force`, remove a stale `source.run-*` by hand, and rerun. Coordination lives outside the moving tree, in `<root>/appdirs/<app>/` (created by `yoho setup`, otherwise on first use): a gate that every lock taker passes through, and a migration journal `migrate.json` written before the first rename. While a journal exists, deploys, rollbacks, Backups, Scheduled Jobs and Server builds refuse ("migration in progress or interrupted"); the next `yoho deploy` or `yoho apply` resumes it from whatever state it finds, and refuses with the journal and the observed paths when the state is not one it expects. A gate left by a killed run is named in the error; remove it by hand. Image pruning is skipped with a warning while another Destination of the App is moving.

**Upgrade every CLI first.** Older Yoho binaries do not know the gate. Upgrade every machine that deploys this App before you set or change `app_dir`. After the move, older binaries still work through the symlink, but a move racing an older binary is unsupported.

#### Same filesystem only

Yoho moves the App directory with a rename, so `app_dir` (its parent, for a new directory) must be on the same filesystem as the current App directory, and `<root>/appdirs` on the same filesystem as `<root>/apps/<app>`. Otherwise it refuses ("on different filesystems") and changes nothing. It never copies and deletes automatically. To move across filesystems, in a maintenance window:

1. Stop traffic or accept downtime: containers bind-mount files from the App directory.
2. On the Server, with no deploy, Backup or Scheduled Job running, copy the current App directory into a new empty `app_dir`, preserving modes and ownership (`cp -a <root>/apps/<app>/<destination>/. /new/app_dir/`), and check the copy.
3. Replace the canonical path with a symlink: `mv <root>/apps/<app>/<destination> <root>/apps/<app>/<destination>.old && ln -s /new/app_dir <root>/apps/<app>/<destination>`. The new directory must hold `.yoho-app.json`, be owned by the deploy user and have mode 0700.
4. Restart (or recreate) the containers of the compose project `yoho-<app>-<destination>`: a running container keeps the bind mounts it resolved when it started, which still point into the old copy.
5. Set `app_dir: /new/app_dir` and run `yoho plan`: it shows no `app_dir` change, because the link already points at `app_dir`.
6. Remove `<root>/apps/<app>/<destination>.old` once everything works.

### Scoped access and SSH routing (`access`, `gate_user`, `gate_network`, `gate_address`, `gate_tsnet_hostname`, `gate_tsnet_tag`, `gate_tsnet_control_url`, `ssh`)

```yaml
destinations:
  production:
    servers: [home]
    access: scoped                                   # operator (default) | scoped
    gate_user: yoho-gate                             # default
    gate_network: tsnet                              # tsnet | public | tailscale; default for `access install`
    gate_tsnet_hostname: yoho-gate-home              # tsnet only; default yoho-gate-<server>
    gate_tsnet_tag: tag:yoho-gate                    # tsnet only; the tag the Gate's node must carry
    gate_tsnet_control_url: https://headscale.example.com  # tsnet only; headscale (TS_CONTROL_URL wins)
    gate_address: yoho-gate-home.tail1234.ts.net     # tsnet default: gate_tsnet_hostname:7022; else the host of servers.*.ssh
    ssh: {via: cloudflare, hostname: ssh.example.com}
```

- `access: scoped` sends `deploy`, `plan`, `rollback`, `releases`, `app ps/logs/stats`, `tui` and `ui` through the Gate as the `gate_user`, and makes every other command that connects fail fast. `YOHO_ACCESS=operator|scoped` overrides it per shell. This option needs the compose runtime. See [Sharing one App with a team](team-access.md).
- `gate_network: tsnet` means the Gate is its own tailnet node (`yoho gate serve` in the root systemd unit `yoho-gate-tsnet.service`) and the Member's tailnet login or tag is the credential; no SSH key, `known_hosts` or `gate_user` is used. The CLI connects to `gate_address` (port 7022 unless it names one), else `gate_tsnet_hostname:7022`, else `yoho-gate-<server>:7022`, always through a tailnet node of its own, `yoho-member-<host>` (a separate device; `TS_AUTHKEY`, `--tailscale-auth-key-file` or a login URL once), never this machine's tailscaled. `gate_tsnet_control_url` points that node at headscale (`TS_CONTROL_URL` wins). `gate_tsnet_hostname` is one DNS label (lowercase letters, digits, dashes); `yoho access install` names the node with it. `gate_tsnet_tag` (default `tag:yoho-gate`) is the tag install advertises and the only tag the CLI accepts on the Gate's node: it connects only to the tailnet peer with that name and tag. Set `gate_address` only when MagicDNS is off (use the node's 100.x address) or the Gate listens on another port.
- `gate_network: tailscale` means OpenSSH serves the Gate user only to tailnet peers and the Member's tailnet login or tag is the credential (any SSH key completes the handshake; the CLI makes one if you have none). The CLI connects to `gate_user@gate_address` (default: `servers.*.ssh`, so set `gate_address` to the Server's tailnet name) and ignores `ssh.via` for the Gate. `gate_network` is also the default of `yoho access install --network`; unset, install keeps the network recorded on the Server, and a first install picks `tsnet` on a Server with systemd (without systemd: `tailscale` when the Server is logged in to a tailnet with Tailscale SSH off, else `public`). `gate_address` is a host or `host:port` without a user. See [Team access over Tailscale](access-tailscale.md).
- `ssh.via: cloudflare` reaches the Destination's only Server through a Cloudflare Tunnel `ssh://` ingress (`cloudflared access ssh --hostname …` as ssh's ProxyCommand), on the operator path and the scoped path. `hostname` must be a plain DNS name. `yoho config check` and `yoho plan` warn when that hostname would be routed by a `cloudflared` Service in the same App (a deploy that restarts the connector drops the SSH session). Gate rollouts still finish on the Server; see [Sharing one App with a team](team-access.md).

### Migration cutover (`migrate`)

A `migrate` block makes the next `yoho deploy` or `yoho apply` of that Destination take over a live App from another platform once, with rollback ([ADR 0012](https://github.com/yoho-build/yoho/blob/main/docs/adr/0012-one-shot-migration-cutover.md)). A Destination without the block, such as a rehearsal Destination, never touches the old stack or the tunnel.

```yaml
destinations:
  production:
    servers: [main]
    migrate:
      from: coolify                # coolify | dokploy | compose (recorded only)
      stop:                        # old running containers; any selector matches
        compose_project: ab12cd    # label com.docker.compose.project
        labels: ["coolify.applicationId=ab12"]
        containers: [old-web]
      claim:                       # no other running container may mount these once stop ran
        paths: [/data/app/postgres]
        volumes: [ab12cd_pgdata]
      tunnel:                      # optional: repoint Cloudflare Tunnel ingress after the deploy
        api_token_secret: CF_API_TOKEN
        hostnames: [app.example.com]
        service: http://yoho-proxy:80   # default
      on_failure: restart_old      # default; or leave
```

The deploy runs, in order:

1. Build and ship images, as usual. The old stack still serves.
2. **Preflight**, read-only: resolve `api_token_secret`, read the tunnel's configuration from the Cloudflare API (account and tunnel come from `proxy.tunnel.token_secret`) and check that every hostname has an ingress rule, list the running containers `stop` selects, and check that only those mount the claimed data. Any failure ends the deploy before anything is stopped. Selecting no container is an error unless `--cutover-allow-empty`; selecting a Yoho container (`yoho-*` or a `yoho.app` label) is always an error.
3. The `pre-cutover` Hook.
4. **Stop** the selected containers with `docker stop` by ID. They are never removed. Their IDs are written to the journal first.
5. **Claim check**: every running container, except this App Destination's, is inspected; a read-write mount of a claimed volume, of a claimed path, or of a directory inside or above it fails the deploy. Read-only mounts are allowed.
6. The normal deploy (`pre-deploy` Hook, health checks, Proxy switch) and the Tunnel connector.
7. **Switch ingress**: the configuration before the switch goes into the journal, then only the `service` of the listed hostnames changes; other rules and the final catch-all stay as they are.
8. The journal is marked `done`, the downtime (from stop to done) is printed, and the `post-cutover` Hook runs.

When a step after 4 fails, `on_failure: restart_old` stops this App's containers, starts the old ones and restores the saved ingress; `leave` keeps everything as it is for `yoho rollback --cutover` or `yoho deploy --cutover-resume` (continues from the journal; every step is idempotent). A deploy refuses while a cutover is unfinished. Once it is `done`, deploys are normal deploys; remove the block whenever you like.

The journal is `<app dir>/cutover.json` (0600) on the Server: the stopped containers, the hostnames, the ingress configuration before the switch and a hash of the one after it. It holds no secret values. The Release that performed the cutover records its id (`cutover` in `release.json`). `yoho migrate plan` runs the preflight alone and accepts the same `--cutover-allow-empty` flag. Railway is not on this Server, so `stop` matches nothing and the plan needs that flag; see [Migrating from Railway](migrating-from-railway.md). `from` stays `coolify`, `dokploy`, or `compose`. `yoho migrate status` prints the journal. With `--json`, each phase emits a `cutover` event (`preflight`, `stopped`, `claims_clear`, `ingress_switched`, `done`, `rolled_back`) with container names, hostnames and timings.

`yoho rollback --cutover` stops this App's containers (by compose project and `yoho.app`/`yoho.destination` labels; never `down`, volumes kept), starts the saved old containers, and restores the saved ingress. It refuses, before changing anything, when the live ingress is neither the one the cutover left nor the saved one (someone edited it since); `--force` restores anyway. It does not revert volumes, database migrations or Scheduled Jobs, and the old stack cannot start if it publishes ports Yoho's Proxy now holds (use `proxy.http_port: 0` and `https_port: 0` behind the tunnel).

The Cloudflare API token needs Account > Cloudflare Tunnel > Edit. It is resolved on your machine, sent only in the `Authorization` header to `api.cloudflare.com`, and redacted from errors. Only remotely managed tunnels (configured in the dashboard, run with a token) can be switched; DNS cutovers stay a manual step or a Hook.

## x-yoho

| Key | Description |
|---|---|
| `proxy.hosts` | Hostnames routed to the Service. Empty: catch-all. Cannot be set with `custom_domains`. |
| `proxy.path_prefixes` | Path prefixes routed to the Service (kamal-proxy `--path-prefix`, e.g. `[/v1, /healthz, /mcp]`). Empty serves `/`. Each entry starts with `/` and has no empty, `.` or `..` segments, `%`, query or fragment (kamal-proxy matches it literally against the decoded, cleaned request path). A path-prefix Service takes TLS from the root Service of its first hostname, so all its hostnames must have root Services with the same `tls` setting; Yoho refuses a mix (within the App, and against other Apps' routes on the Server) and asks you to split the hostnames into separate Services. Use `!override` in Destination compose overlays to replace rather than append. |
| `proxy.strip_path_prefix` | Strip the matched `path_prefix` before forwarding to the Service (kamal-proxy `--strip-path-prefix`). Default `true`; set `false` to forward the full path. |
| `proxy.custom_domains.allow` | On-demand TLS for customer hostnames: a path on this Service or an absolute `http(s)` URL. Requires `tls: true` and no `hosts`. kamal-proxy GETs `?host=` and issues a certificate only on HTTP 200. See [Customer-owned domains](custom-domains.md). |
| `proxy.port` | Container port. Default 80. |
| `proxy.health_path` | Default `/up`. |
| `proxy.health_port` | Optional Proxy HTTP probe port, 1–65535. Omitted: use `proxy.port` (traffic still uses `proxy.port`). Explicit `0` is invalid. |
| `proxy.health_timeout` | Optional positive Go duration per Proxy HTTP probe, e.g. `750ms` or `2s`. Omitted: pinned kamal-proxy default. Empty, zero, negative and unitless values are invalid. Separate from `deploy_timeout` and Docker `healthcheck.timeout`. |
| `proxy.tls` | Let's Encrypt in the Proxy. Leave off behind a tunnel. |
| `proxy.ssl` | Explicit TLS selection; `false` is required for multi-Server Roles behind an external TLS load balancer. Named Tunnel ingress keeps public Proxy ports closed. |
| `proxy.tls_staging` | Use untrusted Let's Encrypt staging certificates for trials. Default false; requires `tls: true`. Changing this updates the route. See [Customer-owned domains](custom-domains.md#staging-trials). |
| `proxy.deploy_timeout`, `drain_timeout` | Seconds; default 30 each. |
| `proxy.response_timeout` | Seconds the Proxy waits for the Service to send response headers (kamal-proxy `--target-timeout`). Omitted: kamal-proxy default, 30s; a slower response gets HTTP 504. A body that streams after its headers is not cut off, so long downloads and video streams do not need this. Must be 1 or more. |
| `proxy.buffering` | Request and response buffering in the Proxy (kamal-proxy `--buffer-*`). Omitted: no buffering (kamal-proxy default; **Kamal turns it on by default**). `requests` / `responses`: `true` or `false`. `max_request_body` / `max_response_body`: bytes; a limit above `0` needs that side's `requests: true` / `responses: true`; `0` or omitted is unlimited; a larger request gets HTTP 413. `memory`: bytes held in memory before a buffer spills to disk, default 1048576. Keep `responses: false` for streams, Server-Sent Events and large downloads. Scoped deploys through the Gate refuse `buffering`: the shared Proxy holds the buffers outside the App's limits. |
| `stateful` | Pin to one Server, stop-first recreate, never scaled. |
| `secrets` | List `["KEY", "NAME:KEY"]` or map `{NAME: KEY}`; `NAME` is the name inside the container. |
| `secrets_as_env` | Default `false`: mount secret files. `true`: use `env_file`; values become container environment variables visible through `docker inspect`. |
| `generate` | `{NAME: kind}`: `password32`, `password64`, `hex32`, `hex64`, `base64_32`, `base64_64`. Created once on the Server. |
| `rotate` | `{NAME: {strategy, user, command}}` for a `generate` key of this Service: how `yoho secrets rotate --generated NAME` applies a new value. `strategy`: `postgres`, `mysql`, `command` (run `command` in this Service's container, current and new value on stdin) or `none`. Default: detected; see [Secrets](secrets.md#rotating-generated-secrets). |
| `release_command` | One-off container from the new image before cutover (migrations). Failure aborts the deploy. |
| `check` | Post-deploy check for a Service the Proxy does not route: `{type, port, path, host, timeout}`. See [Service checks](#service-checks). |
| `backup.volumes` | Named compose volumes to archive. |
| `backup.dump` | Command run in the container; stdout is the dump. |
| `backup.pre_backup` | Run before copying volumes. Without it, the container is paused during the copy. |
| `backup.post_restore` | Run after a restore. |
| `backup.restore_dump` | Command receiving the dump on stdin. Empty: dumps stay on the Server. |
| `backup.verify` | Command run in the restored copy by `yoho backup drill` after it is healthy; nonzero exit fails the drill. |
| `strict_drain` | Swarm only: Proxy routes to tasks instead of the service VIP. |
| `endpoint` | Legacy reserved field; use Destination `connections` for remote Service endpoints. |
| `tags.<tag or Server>.env` | Per-Server environment. See [Per-Server tags](#per-server-tags). |

Stateful rule: a Service with volumes deployed to several Servers without `stateful: true` is an error.

Databases are private by default: other Services reach a Stateful Service by its Service name on the compose network (`postgres://db:5432/app`), so it needs no `ports`. Ports Docker publishes bypass the Server firewall (ufw), so `ports: ["5432:5432"]` puts the database on the internet. `yoho config check`, `yoho plan` and `yoho deploy` warn when a `stateful: true` Service publishes a port on all interfaces (no host IP, `0.0.0.0` or `::`). To reach it from the Server itself or an SSH tunnel, bind to loopback: `ports: ["127.0.0.1:5432:5432"]`. On runtime swarm the routing mesh ignores the host IP and publishes every port on every node, so Yoho warns about any published port of a Stateful Service; it also warns about `network_mode: host`. `yoho backup restore` refuses to load `restore_dump` or run `post_restore` in a Service that publishes any port (loopback included) or uses host networking, and `yoho backup drill` fails the same way.

Log rotation: every Service without its own `logging` gets `logging: {driver: json-file, options: {max-size: "10m", max-file: "3"}}` in the compiled compose (at most about 30 MB of logs per container), as Yoho's own Proxy already does. Set `logging` on a Service to choose anything else; Yoho leaves it untouched. The first `yoho plan` after upgrading to v0.6.0 shows Services without `logging` as `config changed: logging (Yoho's default log rotation since v0.6.0; …)`: the next deploy recreates them once with the default. Yoho also adds nothing, and the daemon setting applies, when the Server's Docker daemon default is another driver (`local`, `journald`, a log shipper; `docker info` shows it as Logging Driver), or when the daemon is json-file with its own `log-opts` in `/etc/docker/daemon.json` (or the rootless `~/.config/docker/daemon.json`; a daemon.json the deploy user cannot read counts as having them). If `docker info` fails, `yoho plan` and `yoho deploy` stop with an error instead of guessing, since a wrong guess would recreate every Service.

Upgrading: the first deploy after upgrading to a Yoho with this default shows every Service as changed and recreates each one once (Stateful Services stop first, so databases restart); later plans are clean. A team running mixed Yoho versions against the same Destination flips the setting back and forth on every deploy, so upgrade the CLI together. Rolling back to a Release deployed before v0.6.0 runs it without the log default and recreates its Services (Stateful Services stop first); the next deploy recreates them again. `yoho rollback` warns about it, naming the Services.

`yoho config check` also warns when a Service's `environment` (including `env_file` values) uses another Service's name, `container_name` or network alias as a host, such as `postgres://u@analytics-db:5432/x`, without a `depends_on` path to it. Compose may then start the Service first, and the deploy fails as "did not become healthy". Add `depends_on: {analytics-db: {condition: service_healthy}}` (`service_started` when the target has no healthcheck); under Swarm, where `depends_on` is ignored, make the app retry.

A proxied Service needs a compose `healthcheck` (an error under swarm, a warning under compose). This example executes `wget`, so the image must include it. For a curl-only image, change the healthcheck test to execute `curl` instead:

```yaml
services:
  web:
    image: shop
    healthcheck: {test: ["CMD", "wget", "-qO-", "http://127.0.0.1:3000/up"], interval: 5s}
    x-yoho:
      proxy: { hosts: [shop.example.com], port: 3000 }
```

## Service checks

A proxied Service is checked by the Proxy (`proxy.health_path`). For a Service the Proxy does not route, such as a WebSocket sync server or an MQTT broker that a Cloudflare Tunnel reaches directly, `x-yoho.check` tells Yoho how to check that it serves after a deploy:

```yaml
services:
  sync:
    image: sync
    x-yoho:
      check: { type: websocket, port: 8080, path: /sync }
  mqtt:
    image: eclipse-mosquitto:2
    x-yoho:
      check: { type: tcp, port: 1883, timeout: 1m }
```

| Field | Meaning |
|---|---|
| `type` | Required. `tcp`: the port accepts a connection. `http`: `GET path` answers 200–399 (redirects are not followed). `websocket`: the upgrade handshake to `path` answers `101 Switching Protocols` with a valid `Sec-WebSocket-Accept`; Yoho closes the connection right after the headers. |
| `port` | Required. Container port, 1–65535. |
| `path` | `http` and `websocket`: request path, with an optional query. Default `/`. |
| `host` | `http` and `websocket`: the `Host` header. Default `localhost`. |
| `timeout` | Go duration the deploy retries the check, e.g. `30s` or `2m`. Default `30s`, at most `10m`. |

After the Service's containers are running (and healthy, when they have a Docker healthcheck), Yoho runs the check from the Server against each container's address on the App's compose network, once a second until it passes or `timeout` ends. Nothing is installed on the Server or needed in the image: from your machine the connection opens through the SSH connection (`ssh -W`, so the Server's sshd must allow TCP forwarding, `AllowTcpForwarding yes` or `local`); a scoped deploy's Gate connects directly. A failing check fails the deploy with `Service sync check failed: …`. The new containers stay running (non-Proxy Services are replaced stop-first), so the hint names `yoho rollback <previous version>` when there is a previous Release; a rollback does not revert volumes or migrations. Each Release records its check, so `yoho rollback` runs the check of the Release it goes back to.

`yoho app ps` adds a `CHECK` column (`ok`, `failed: …`, `failed: not running` for a stopped container of a checked Service, or `-` for Services without a check), and `yoho tui` and `yoho ui` show a failed check as `unhealthy` and the result in the container details. They run each check once (2s per container, at most 4 at a time, read-only) for the running containers of the current Release.

A changed check shows in `yoho plan` as `check changed`; the deploy runs it and restarts nothing for it. Yoho refuses a check together with `proxy` (use `proxy.health_path`), on `network_mode: none` or a network shared with another container (`service:` / `container:`; declare the check on that Service), on a one-shot job that another Service waits on with `service_completed_successfully`, and under `runtime: swarm` (not supported yet). With `network_mode: host` Yoho checks `127.0.0.1` on the Server.

## Files from the App directory

Compose resolves `./relative` bind sources on your machine; the Server has no such path. Yoho ships them instead:

- A **read-only** bind mount whose source is inside the App directory (a file or a directory tree), and a top-level `configs:` `file:` there, is uploaded with each deploy to `<root>/apps/<app>/<destination>/files/<hash>/<name>` with its file modes, and the compiled compose points at that copy. `.yoho/` is never shipped.
- The directory is named after a hash of the content, so unchanged files keep their path (no container recreate) and a change shows in `yoho plan` as `config changed: labels, volumes`. Each Release keeps the files it was deployed with, so `yoho rollback` mounts the old content; they are removed when no retained Release or container uses them.
- The total is capped at 50 MB. Bake larger files into an image or keep them in a named volume.
- A **writable** bind mount inside the App directory is an error: state belongs in a named volume.
- Sources outside the App directory (`/var/run/docker.sock`, `/etc/ssl/certs`) are paths on the Server and are left alone. `yoho config check` warns when one looks like a path on your machine (`/Users/...`, `/Volumes/...`, your home directory).
- Under `runtime: swarm` bind mounts from the App directory are an error; Yoho does not ship files to swarm nodes.

```yaml
services:
  clickhouse:
    image: clickhouse/clickhouse-server:24
    volumes:
      - ./clickhouse/init.sql:/docker-entrypoint-initdb.d/init.sql:ro  # shipped per Release
      - chdata:/var/lib/clickhouse                                      # state: named volume
volumes:
  chdata:
```

## Preview Destinations

```yaml
previews:
  from: staging
  host: "{name}.preview.example.com"
  max_active: 10
```

`from` names one configured compose Destination with operator access. `host`
must contain `{name}` and render valid DNS hostnames; include `{service}` when
several proxied Services have hosts. Optional `max_active` (0 or omitted for
unlimited) caps active previews on `preview up`, hinting to prune. Previews
reuse the template's overlays, Servers and secrets, with separate App
directories and named volumes. They exclude Migration Cutover, Backup jobs,
tunnel management and fixed subnets. See [Preview environments](previews.md) for
`up`, `down`, `prune`, limits and CI setup.

## Roles and connections

Compose Destinations may opt into `roles: {NAME: {services: [...], servers: [...]}}`
and `connections: {NAME: {service: db, port: 5432, consumers: [web]}}`.
Every Service must belong to one Role; Stateful Services and connection providers
must resolve to exactly one Server. A connection with `instances: true` lifts that
for its provider: consumers address each Server's copy as `<server>.m.<service>`
(see [Instance connections](roles.md#instance-connections)). Every participating
Server needs an effective private address. See [Roles](roles.md) for networking,
ingress, ownership and moves.

## Per-Server tags

```yaml
servers:
  a: {ssh: root@a, tags: [eu, canary]}
  b: {ssh: root@b}
```

```yaml
services:
  web:
    environment: {REGION: us}
    x-yoho:
      tags:
        eu: {env: {REGION: eu}}
        canary: {env: {FEATURE_X: "1"}}
        b: {env: {NODE_NAME: beta}}   # a Server name selects that Server
```

`servers.<name>.tags` lists lowercase tags (`^[a-z0-9][a-z0-9-]*$`, no repeats,
never a Server name). Each Server's name is also an implicit tag. On each Server,
Yoho starts from the Compose `environment`, then applies every matching tag in the
Server's `tags` order, then the Server's own name; a later value wins. In the example
`web` gets `REGION=eu FEATURE_X=1` on `a` and `REGION=us NODE_NAME=beta` on `b`.
Tags only set environment: no secrets, labels or other keys. Keys must match
`^[A-Za-z_][A-Za-z0-9_]*$` and may not start with `YOHO_`; a selector that is
neither a Server name nor a tag is an error naming the known ones. `yoho plan`
shows `config changed: environment` on each Server whose value changes.
Tags work with and without Roles; they need the Compose runtime and operator
access (`x-yoho.tags supports the compose runtime only` / `x-yoho.tags requires
operator access`).
