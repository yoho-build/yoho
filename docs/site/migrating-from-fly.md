# Migrating from Fly.io

Let your AI agent do it: the `yoho-migrate-fly` skill (installed by `yoho skill install`, or [read it on GitHub](https://github.com/yoho-build/yoho/blob/main/skills/yoho-migrate-fly/SKILL.md)) walks through converting `fly.toml`, dumping Fly Postgres over `fly proxy`, copying Fly Volumes, syncing Tigris buckets with `rclone`, cutover, and rollback.

## What maps where

| Fly.io | Yoho |
| --- | --- |
| `fly.toml` | `compose.yaml` + `yoho.yml` |
| `[http_service]` (`internal_port`, checks) | `x-yoho.proxy` (`hosts`, `port`, `health_path`, `tls: true`) + Compose `healthcheck` |
| `[deploy] release_command` | `x-yoho.release_command` |
| `[processes]` (`app`, `worker`) | Separate Services in `compose.yaml` sharing the image with each `command:` |
| `[env]` | Compose `environment:` |
| `fly secrets` | `.yoho/secrets` (1Password/Bitwarden refs) + `x-yoho.secrets` |
| `[[mounts]]` (Fly Volume) | Named Docker volume on a `x-yoho.stateful: true` Service with `x-yoho.backup.volumes` |
| Fly Postgres / Managed Postgres | Postgres Stateful Service (`yoho init --template postgres`, `x-yoho.stateful: true`, `x-yoho.backup.dump`) |
| Tigris object storage | Cloudflare R2, Backblaze B2, S3, or `rustfs` ([Object storage](object-storage.md)), synced with `rclone` |
| `<app>.internal` (6PN) | Compose Service name (or [Roles](roles.md) Connections + [WireGuard mesh](mesh.md) across Servers) |
| Fly Anycast / TLS | kamal-proxy Let's Encrypt TLS on 80/443, or Cloudflare proxy / [Cloudflare Tunnel](cloudflare-tunnel.md) |

### What changes operationally

- **Single Server by default.** Fly Machines can run across multiple regions with `fly-replay` and LiteFS. Yoho deploys your Compose App to one Server (add Cloudflare in front for global caching) or across multiple Servers with [Roles](roles.md) and [Postgres replication](postgres-replication.md) when needed.
- **Bind `0.0.0.0`.** Containers inside Docker Compose should bind `0.0.0.0:<port>` rather than IPv6-only `fly-local-6pn`.
- **`FLY_*` env vars.** Remove dependencies on `FLY_REGION`, `FLY_APP_NAME`, or `FLY_PRIVATE_IP`, or set explicit values in `environment:` / `x-yoho.tags.<tag>.env`.

## 1. Inventory (read-only)

Inspect `fly.toml` and list live state without reading secret values:

```sh
fly status -a <app>
fly secrets list -a <app>          # names and digests only
fly volumes list -a <app>
fly certs list -a <app>
```

Check Postgres major version and extensions (`SHOW server_version;`, `SELECT extname FROM pg_extension;`) and list any Tigris buckets (`fly storage list`).

## 2. Write compose.yaml, yoho.yml, and .yoho/secrets

1. Fly apps usually already ship a `Dockerfile`. Keep it and verify `wget` or `curl` is installed for the Compose healthcheck.
2. Run `yoho init` (add `--template postgres,redis,rustfs` as needed).
3. Translate `[processes]` to Services (`web` with `x-yoho.proxy` and no `ports:` / `container_name:`, `worker` with its `command:`), `[deploy].release_command` to `x-yoho.release_command`, and `[[mounts]]` to named volumes on `x-yoho.stateful: true` Services.
4. Pin Postgres to the same major version as Fly Postgres and generate a fresh password with `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or store a new alphanumeric password in 1Password/Bitwarden for composed `DATABASE_URL`).
5. Put every secret from `fly secrets list` into 1Password or Bitwarden, reference them in `.yoho/secrets`, and declare per-Service keys in `x-yoho.secrets` (`secrets_as_env: true` if read from env).
6. Configure [Backups](backups.md) in `yoho.yml`, then run `yoho config check` and `yoho secrets list`.

## 3. Deploy first while Fly.io still serves

Deploy with a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}`, empty `proxy.hosts`) or a staging hostname so Fly keeps serving live traffic:

```sh
yoho setup --plan
yoho plan
yoho deploy
yoho app ps
```

If migrating Tigris buckets, run an initial online `rclone sync tigris:<bucket> dst:<bucket> --checksum --progress` using `RCLONE_CONFIG_*` env vars (never argv; see [Object storage](object-storage.md#moving-data-in)).

## 4. Move Postgres, Fly Volumes, and Tigris

1. **Freeze writes**: scale app Machines to zero (`fly scale count 0 -a <app>`) or enable maintenance mode.
2. **Dump Fly Postgres** over `fly proxy` (or the Managed Postgres direct connection string; never commit `*.dump`):
   ```sh
   fly proxy 15432:5432 -a <pg-app-name>
   # in another terminal:
   pg_dump "postgresql://postgres:<password>@127.0.0.1:15432/<db>" \
     --format=custom --no-owner --no-privileges \
     --file=fly.dump
   ```
   Restore over SSH (`yoho app exec` does not forward stdin):
   ```sh
   ssh root@YOUR_SERVER \
     'docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --exit-on-error --clean --if-exists' \
     < fly.dump
   ```
3. **Copy Fly Volumes** (for SQLite, use `.backup` first before tarring):
   ```sh
   fly ssh console -a <app> -C 'tar -C /data -czf - .' > volume.tar.gz
   ssh root@YOUR_SERVER \
     'docker run --rm -i -v yoho-<app>-production_<vol>:/target alpine sh -eu -c "tar -xzf - -C /target"' \
     < volume.tar.gz
   ```
4. **Final Tigris sync**: rerun `rclone sync ... --checksum` and require `rclone check` to report `0 differences found`.
5. Compare row counts and file counts before switching traffic.

## 5. Rehearse, cut over, and roll back

- **Rehearse first** on a second Destination with a restored copy of the data and `proxy: {tunnel: null}` in `yoho.rehearsal.yml`.
- **Cut over**: set production `x-yoho.proxy.hosts`, run `yoho deploy`, and replace Fly's DNS A/AAAA/CNAME records with the Server IP or Cloudflare Tunnel (or `yoho tunnel route --hostname HOST --to proxy`).
- Verify live responses, TLS certificates, `yoho proxy logs`, `yoho app logs`, `yoho doctor`, and `yoho backup drill`.
- **Roll back**: point DNS / Tunnel back to Fly.io and run `fly scale count <n> -a <app>`. Fly Postgres and Volumes still hold the pre-freeze state.
- **Clean up**: delete local dumps/tarballs, rotate third-party secrets that lived in `fly secrets`, run `yoho schedule install`, and destroy Fly apps, volumes, and Tigris buckets only after several days of clean production traffic.
