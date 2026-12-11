# Migrating from Render

Let your AI agent do it: the `yoho-migrate-render` skill (installed by `yoho skill install`, or [read it on GitHub](https://github.com/yoho-build/yoho/blob/main/skills/yoho-migrate-render/SKILL.md)) walks through converting `render.yaml` Blueprints, containerizing native runtimes, dumping Render Postgres, copying Persistent Disks, cutover, and rollback.

## What maps where

| Render | Yoho |
| --- | --- |
| `render.yaml` Blueprint | `compose.yaml` + `yoho.yml` |
| Web Service (`type: web`) | Proxied Service (`x-yoho.proxy`: `hosts`, `port`, `health_path`, `tls: true`) |
| Background Worker (`type: worker`) | Non-proxied Service (restarts stop-first on deploy) |
| Private Service (`type: pserv`) | Internal Compose Service (no `ports:`, reachable by Service name) |
| Static Site (`type: static`) | Multi-stage Dockerfile ending in `nginx:alpine` or `caddy:alpine` behind `x-yoho.proxy` |
| `preDeployCommand` | `x-yoho.release_command` (runs from the new image before Proxy cutover) |
| `healthCheckPath` | `x-yoho.proxy.health_path` + Compose `healthcheck` |
| Render Postgres | Postgres Stateful Service (`yoho init --template postgres`, `x-yoho.stateful: true`, `x-yoho.backup`) |
| Render Key Value (Redis) | Redis/Valkey Stateful Service (`yoho init --template redis`) |
| Persistent Disk | Named volume on a `x-yoho.stateful: true` Service with `x-yoho.backup.volumes` |
| Secret Files (`/etc/secrets/<name>`) | Yoho file secrets (`/run/secrets/<NAME>`, `<NAME>_FILE`) |
| Cron Job (`type: cron`) | Dedicated scheduler/worker Service or host systemd timer (Yoho Scheduled Jobs are for Backups only) |
| Pull Request Previews | [Preview environments](previews.md) (`yoho preview up --name pr-N`) |

### Gotchas

- **Port 10000 default.** Render sets `PORT=10000` for native runtimes. Set `PORT` explicitly in Compose `environment:` and match `x-yoho.proxy.port`.
- **Secret file paths.** Render mounts Secret Files at `/etc/secrets/<file>`. Yoho mounts secrets at `/run/secrets/<NAME>` with `<NAME>_FILE=/run/secrets/<NAME>`. Update the app path or set `secrets_as_env: true` for env-based secrets.
- **`fromService` / `RENDER_*` vars.** Replace Render service hostnames with Compose Service names (`api:8000`, `db:5432`, `redis:6379`) and replace `RENDER_GIT_COMMIT` with `YOHO_VERSION`.

## 1. Inventory and containerize

1. Read `render.yaml` and list dashboard-only env var names, Environment Groups, Secret Files, Persistent Disks, and custom domains. Never export or commit secret values.
2. Services already using `runtime: docker` keep their `Dockerfile`. For native runtimes (`node`, `python`, `go`, `ruby`, `rust`, `elixir`), write a multi-stage `Dockerfile` matching `buildCommand` and `startCommand`, include `wget` or `curl` for healthchecks, and add `.dockerignore`.

## 2. Write compose.yaml, yoho.yml, and .yoho/secrets

Run `yoho init` (add `--template postgres,redis` as needed):

- Pin Postgres to the same major version as Render Postgres (`SHOW server_version;`).
- Generate a fresh `POSTGRES_PASSWORD` on the Server with `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or store a new alphanumeric password in 1Password/Bitwarden when composing `DATABASE_URL` in `.yoho/secrets`). Never reuse Render's database password.
- Put secret references only in `.yoho/secrets` (`KEY=$(op read op://...)`) and list only the keys each Service needs under `x-yoho.secrets`.
- Configure local and off-Server [Backups](backups.md) in `yoho.yml`.
- Validate with `yoho config check` and `yoho secrets list`.

## 3. Deploy first while Render still serves

Deploy using a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}`, empty `proxy.hosts`) or a staging hostname so Render keeps serving live traffic:

```sh
yoho setup --plan
yoho plan
yoho deploy
yoho app ps
```

## 4. Move Render Postgres and Persistent Disks

1. **Freeze writes**: suspend web and worker services in the Render dashboard (or enable maintenance mode).
2. **Dump Render Postgres** using the External Database URL (never commit `*.dump`):
   ```sh
   pg_dump "$RENDER_EXTERNAL_DATABASE_URL" \
     --format=custom --no-owner --no-privileges \
     --file=render.dump
   ```
3. **Restore over SSH** (`yoho app exec` does not forward stdin; `--clean --if-exists` handles tables created by the first deploy's `release_command`):
   ```sh
   ssh root@YOUR_SERVER \
     'docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --exit-on-error --clean --if-exists' \
     < render.dump
   ```
4. **Copy Persistent Disks** (if used): stream a tarball over Render SSH, stop the target Yoho Service, and extract into its named volume:
   ```sh
   ssh <service>@ssh.<region>.render.com 'tar -C /var/data -czf - .' > disk.tar.gz
   ssh root@YOUR_SERVER \
     'docker run --rm -i -v yoho-<app>-production_<vol>:/target alpine sh -eu -c "tar -xzf - -C /target"' \
     < disk.tar.gz
   ```
5. Compare row counts against Render before switching traffic.

## 5. Rehearse, cut over, and roll back

- **Rehearse first** on a second Destination with a restored copy of the data and `proxy: {tunnel: null}` in `yoho.rehearsal.yml`.
- **Cut over**: set production `x-yoho.proxy.hosts` (direct 80/443 with `tls: true`, or named [Cloudflare Tunnel](cloudflare-tunnel.md)), run `yoho deploy`, then switch DNS or `yoho tunnel route --hostname HOST --to proxy`.
- Verify live responses, `yoho proxy logs`, `yoho app logs`, `yoho doctor`, and `yoho backup drill`.
- **Roll back**: point DNS / Tunnel ingress back to Render and resume the Render services. Render still holds the pre-freeze database and disk.
- **Clean up**: delete local dump/tar files, rotate third-party API secrets that lived in Render, run `yoho schedule install`, and delete Render services only after several days of verified production traffic.
