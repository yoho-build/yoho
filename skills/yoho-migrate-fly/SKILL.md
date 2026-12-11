---
name: yoho-migrate-fly
description: Move a Fly.io app (fly.toml, Machines, multi-process apps, Fly Postgres or Managed Postgres, Fly Volumes, and Tigris buckets) to Yoho on your own Server. Use when the user wants to migrate from Fly.io, convert fly.toml to compose.yaml and yoho.yml, dump Fly Postgres over fly proxy, copy Fly Volumes, sync Tigris to R2 or RustFS, or move off Fly.io.
---

# Fly.io to Yoho

Playbook for moving an app from Fly.io to Yoho on your own Server. It assumes the `yoho` skill (or `yoho --help`) for general commands; read `skills/yoho/references/config-reference.md` when editing `yoho.yml` and `x-yoho`.

Ground rules:

- Ask before changing the repo, the Server, DNS, Cloudflare, or Fly.io. Inventory is read-only.
- Never print, echo, redirect, or commit secret values. `fly secrets list` prints names and digests only (safe); never dump container env values from `fly ssh console`.
- Never delete volumes or run `docker compose down -v`. Keep Fly Machines stopped (not destroyed) until Yoho is verified for several days.
- Never run `docker buildx history` on a Server.

## 1. Inventory (read-only)

Inspect `fly.toml` (for every app in the stack) and run read-only Fly CLI commands:

```sh
fly status -a <app>
fly secrets list -a <app>          # names and digests only, never values
fly volumes list -a <app>
fly certs list -a <app>
```

Record:

- `[build]` (Dockerfile, build args, or buildpack), `[env]` (non-secret vars), `[http_service]` / `[[services]]` (`internal_port`, health checks, concurrency, `auto_stop_machines`).
- `[deploy] release_command`.
- `[processes]` (e.g. `app`, `worker`, `cron`) and `[[mounts]]` (volume name, destination path).
- Private 6PN networking: any references to `<other-app>.internal`, `top1.nearest.of.<app>.internal`, `fly-local-6pn`, or `FLY_REGION` / `FLY_APP_NAME` / `FLY_ALLOC_ID`.
- Databases: Fly Postgres (legacy unmanaged `fly pg` cluster) or Fly Managed Postgres (MPG), plus Upstash Redis for Fly.
- Object storage: Tigris buckets (`fly storage list`).
- Multi-region setup: note whether the app uses LiteFS, Postgres read replicas, or `fly-replay` headers across regions.

## 2. Map Fly.io concepts to Yoho

| Fly.io | Yoho |
| --- | --- |
| `fly.toml` | `compose.yaml` + `yoho.yml` |
| `[http_service]` (`internal_port`, checks) | `x-yoho.proxy` (`hosts`, `port`, `health_path`, `tls: true`) + Compose `healthcheck` |
| `[deploy] release_command` | `x-yoho.release_command` |
| `[processes]` (`app`, `worker`) | Separate Services in `compose.yaml` sharing the same built image (one builds, others reference the image or build the same context with different `command:`) |
| `[env]` | Compose `environment:` |
| `fly secrets` | `.yoho/secrets` (1Password/Bitwarden refs) + `x-yoho.secrets` |
| `[[mounts]]` (Fly Volume) | Named Docker volume on a `x-yoho.stateful: true` Service with `x-yoho.backup.volumes` |
| Fly Postgres / Managed Postgres | Postgres Stateful Service (`yoho init --template postgres`, `x-yoho.stateful: true`, `x-yoho.backup.dump`) |
| Tigris object storage | External S3-compatible store (Cloudflare R2, B2, S3) or `rustfs` (`yoho init --template rustfs`), copied with `rclone sync` |
| `<service>.internal` (6PN) | Compose Service name on the default network (or Yoho Roles Connections + WireGuard mesh across Servers) |
| Fly Anycast / TLS certs | kamal-proxy Let's Encrypt TLS on 80/443, or Cloudflare proxy / Cloudflare Tunnel for global edge CDN |

Be explicit about differences:
- Fly.io runs Machines across multiple regions with `fly-replay`. Yoho runs your Compose App on one Server (with optional Cloudflare CDN in front for global caching) or across multiple Servers using Compose Roles and a WireGuard mesh (see `docs/site/roles.md` and `docs/site/mesh.md`). Apps using LiteFS or `fly-replay` should simplify to a single-primary database on one Server unless multi-Server replication is intentionally configured.
- Bind servers to `0.0.0.0` (not IPv6-only `[::]` or `fly-local-6pn`) inside Docker Compose containers.
- Remove `FLY_REGION` / `FLY_PRIVATE_IP` assumptions or provide static values in `environment:` / `x-yoho.tags.<tag>.env`.

## 3. Write compose.yaml, yoho.yml, and .yoho/secrets

1. Fly apps usually already have a `Dockerfile`. Keep it, ensure `wget` or `curl` is available for healthchecks, and check that `CMD`/`ENTRYPOINT` listens on `0.0.0.0:<port>`.
2. Run `yoho init` (plus `--template postgres,redis,rustfs` as needed).
3. Map `[processes]` to Services in `compose.yaml`:
   - `web`: `build: .`, `restart: unless-stopped`, `healthcheck`, `x-yoho.proxy` (`hosts`, `port`, `health_path`, `tls`), `x-yoho.release_command` (if `[deploy].release_command` was set). No `ports:` or `container_name:`.
   - `worker`: same `build:` (or shared image), `command:` from `[processes].worker`, `restart: unless-stopped`, `depends_on: {db: {condition: service_healthy}}`.
4. Pin Postgres major version to match Fly Postgres (`SHOW server_version;`). Use `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or a fresh password in 1Password/Bitwarden for composed `DATABASE_URL`) rather than reusing Fly's database password.
5. Put every secret from `fly secrets list` into 1Password/Bitwarden and reference them in `.yoho/secrets`. Declare only the keys each Service uses in `x-yoho.secrets` (add `secrets_as_env: true` if the app reads env vars).
6. Add `backups.targets` and `backups.jobs` in `yoho.yml`. Run `yoho config check` and `yoho secrets list`.

## 4. First deploy while Fly.io still serves

1. Deploy initially with a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}` and empty `proxy.hosts`) or a staging hostname.
2. Run `yoho setup --plan` (get approval before `yoho setup`), `yoho plan`, `yoho deploy`, `yoho app ps`.
3. For Tigris buckets, run an initial online `rclone sync tigris:<bucket> dst:<bucket> --checksum --progress` using `RCLONE_CONFIG_*` environment variables (never argv).

## 5. Move Postgres, Fly Volumes, and Tigris buckets

1. **Freeze writes**: scale app Machines to 0 (`fly scale count 0 -a <app>`) or enable maintenance mode so no writes land during dump/copy.
2. **Dump Fly Postgres** (never commit `*.dump`, never save the DB password to git):
   - Tunnel to the Fly Postgres primary on a local port:
     ```sh
     fly proxy 15432:5432 -a <pg-app-name>
     ```
   - In another terminal, dump over the tunnel (for Managed Postgres, use its direct connection string or `fly mpg proxy`):
     ```sh
     pg_dump "postgresql://postgres:<password>@127.0.0.1:15432/<db>" \
       --format=custom --no-owner --no-privileges \
       --file=fly.dump
     ```
   - Restore over SSH (`yoho app exec` does not forward stdin):
     ```sh
     ssh root@YOUR_SERVER \
       'docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --exit-on-error --clean --if-exists' \
       < fly.dump
     ```
3. **Copy Fly Volumes** (SQLite, uploaded files, etc. — stop the app process writing to the volume first or use SQLite `.backup` before copying):
   - Stream a tar archive from the Fly Machine (or fetch via `fly ssh sftp get`):
     ```sh
     fly ssh console -a <app> -C 'tar -C /data -czf - .' > volume.tar.gz
     ```
   - Stop the target Yoho Service, load into its named volume on the Server, fix ownership if needed, and restart:
     ```sh
     ssh root@YOUR_SERVER \
       'docker run --rm -i -v yoho-<app>-production_<vol>:/target alpine sh -eu -c "tar -xzf - -C /target"' \
       < volume.tar.gz
     ```
4. **Final Tigris sync**: re-run `rclone sync ... --checksum` and verify `rclone check` reports `0 differences found`.
5. **Verify**: compare database row counts (`yoho app exec db -- psql -U postgres -d postgres -c '...'`) and volume file counts before switching traffic.

## 6. Cutover, rollback, and cleanup

1. Rehearse on a second Destination first when the App matters (`proxy: {tunnel: null}` in `yoho.rehearsal.yml`, restored copy of data).
2. Set production `x-yoho.proxy.hosts` (direct 80/443 with `tls: true`, or named Cloudflare Tunnel), run `yoho config check` and `yoho deploy`.
3. Update DNS (replace Fly A/AAAA/CNAME records with the Server IP or Cloudflare Tunnel CNAME) or switch Tunnel routes (`yoho tunnel route --hostname HOST --to proxy`).
4. Verify public health URLs, TLS certificate issuance, `yoho proxy logs`, `yoho app logs`, `yoho doctor`, and `yoho backup run` + `yoho backup drill`.
5. **Rollback**: point DNS / Tunnel ingress back to Fly.io and scale the Fly Machines back up (`fly scale count <n> -a <app>`). Fly Postgres and Volumes still hold the pre-freeze state.
6. **Cleanup**: delete local `*.dump` / `volume.tar.gz`, rotate all third-party secrets that lived in `fly secrets`, run `yoho schedule install`, and destroy Fly apps/volumes/Tigris buckets only after several days of verified production traffic.
