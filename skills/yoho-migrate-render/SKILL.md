---
name: yoho-migrate-render
description: Move a Render stack (render.yaml Blueprint, Web Services, Background Workers, Private Services, Cron Jobs, Render Postgres, Key Value / Redis, and Persistent Disks) to Yoho on your own Server. Use when the user wants to migrate from Render, replace render.yaml with compose.yaml and yoho.yml, dump Render Postgres, copy Persistent Disks, or cut Render compute and database bills.
---

# Render to Yoho

Playbook for moving an app from Render to Yoho on your own Server. It assumes the `yoho` skill (or `yoho --help`) for general commands; read `skills/yoho/references/config-reference.md` when editing `yoho.yml` and `x-yoho`.

Ground rules:

- Ask before changing the repo, the Server, DNS, Cloudflare, or Render. Inventory is read-only.
- Never print, echo, redirect, or commit secret values. Read env var *names* and Render Environment Group names only; create fresh secrets in 1Password or Bitwarden and rotate third-party keys after cutover.
- Never delete volumes or run `docker compose down -v`. Keep Render services intact until Yoho is verified for several days.
- Never run `docker buildx history` on a Server.

## 1. Inventory (read-only)

Inspect `render.yaml` (if the repo uses Blueprints) and confirm dashboard-only settings with the user:

- Services by type: `web` (Web Services), `worker` (Background Workers), `pserv` (Private Services), `cron` (Cron Jobs), `static` (Static Sites).
- Build and runtime: `runtime: docker` (existing Dockerfile) vs native runtimes (`node`, `python`, `go`, `ruby`, `rust`, `elixir`) with `buildCommand`, `startCommand`, `preDeployCommand`, `healthCheckPath`, and `rootDir`.
- Datastores: Render Postgres (version, plan, extensions, external connection URL), Render Key Value (Redis/Valkey-compatible), Persistent Disks (`disk.mountPath`, size).
- Environment variable *names* (per-service + shared Environment Groups) and Secret Files (`/etc/secrets/<filename>`). Note `RENDER_*` auto-injected vars and `fromDatabase` / `fromService` wiring in `render.yaml`.
- Custom domains, redirects/rewrites (for Static Sites), and auto-deploy branch.

## 2. Map Render concepts to Yoho

| Render | Yoho |
| --- | --- |
| `render.yaml` Blueprint | `compose.yaml` + `yoho.yml` |
| Web Service (`type: web`) | Proxied Service (`x-yoho.proxy` with `hosts`, `port`, `health_path`, `tls: true`) |
| Background Worker (`type: worker`) | Non-proxied Service (restarts stop-first on deploy) |
| Private Service (`type: pserv`) | Internal Compose Service (no `ports:`, reachable by Service name on the Compose network) |
| Static Site (`type: static`) | Multi-stage Dockerfile ending in `nginx:alpine` or `caddy:alpine` behind `x-yoho.proxy` (plus Cloudflare CDN if desired) |
| `preDeployCommand` | `x-yoho.release_command` (runs from the new image before Proxy cutover) |
| `healthCheckPath` | `x-yoho.proxy.health_path` + Compose `healthcheck` |
| Render Postgres | Postgres Stateful Service (`yoho init --template postgres`, `x-yoho.stateful: true`, `x-yoho.backup.dump`) |
| Render Key Value (Redis) | Redis/Valkey Stateful Service (`yoho init --template redis`) |
| Persistent Disk | Named Docker volume on a `x-yoho.stateful: true` Service with `x-yoho.backup.volumes` |
| Secret Files (`/etc/secrets/<name>`) | Yoho default file secrets (`/run/secrets/<NAME>`, or bind/read via `<NAME>_FILE`) |
| Cron Job (`type: cron`) | Dedicated scheduler/worker Service or host systemd timer (Yoho Scheduled Jobs are for Backups only) |
| Pull Request Previews | `yoho preview up --name pr-N` from GitHub Actions |

Be explicit about differences:
- Render's `PORT` defaults to `10000` for native runtimes; set `PORT` explicitly in `environment:` (e.g. `3000` or `10000`) and match `x-yoho.proxy.port`.
- Render Secret Files live at `/etc/secrets/<file>` (and the app root); Yoho mounts file secrets at `/run/secrets/<NAME>` with `<NAME>_FILE=/run/secrets/<NAME>`. Update the path or symlink in the entrypoint if the app hardcodes `/etc/secrets/`.
- Replace `fromService` hostnames (`*.onrender.com` or internal Render service names) with plain Compose Service names (e.g. `api:8000`, `db:5432`, `redis:6379`).

## 3. Containerize native services

For services that did not already use `runtime: docker`:

1. Write a multi-stage `Dockerfile` matching the Render `buildCommand` and `startCommand` (pin Node/Python/Go/Ruby/Rust versions from `.node-version`, `.python-version`, `go.mod`, `.ruby-version`, or `render.yaml`).
2. Ensure the runtime image has `wget` or `curl` for the Compose healthcheck.
3. Add `.dockerignore` (`.git`, `node_modules`, `.venv`, `.env*`).
4. Drop `RENDER_*` environment variable dependencies (`RENDER_EXTERNAL_URL` -> explicit `APP_URL` in `environment:` or `compose.<dest>.yaml`; `RENDER_GIT_COMMIT` -> `YOHO_VERSION`).

## 4. Write compose.yaml, yoho.yml, and .yoho/secrets

1. Run `yoho init` (plus `--template postgres,redis` as needed).
2. Pin Postgres major version to match Render Postgres (`SHOW server_version;`). Set `x-yoho.stateful: true`, `restart: unless-stopped`, and `x-yoho.backup` (`dump`, `restore_dump`, `volumes`).
3. Give each Service only the secrets it needs in `x-yoho.secrets` (add `secrets_as_env: true` if the app reads env vars instead of `/run/secrets/<NAME>`).
4. Generate a fresh `POSTGRES_PASSWORD` on the Server (`x-yoho.generate: {POSTGRES_PASSWORD: password32}`), or store a new alphanumeric password in 1Password/Bitwarden when composing `DATABASE_URL` in `.yoho/secrets`. Never copy Render's database password.
5. Configure `backups.targets` (local + off-Server) and `backups.jobs` in `yoho.yml`.
6. Validate: `yoho config check`, `yoho secrets list`.

## 5. First deploy while Render still serves

1. Deploy initially with a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}` and empty `proxy.hosts`) or a staging domain so Render keeps serving live traffic.
2. Run `yoho setup --plan` (get user approval before `yoho setup`), `yoho plan`, `yoho deploy`, `yoho app ps`.
3. Verify the app boots cleanly against the empty database and Redis.

## 6. Migrate Postgres and Persistent Disks

1. **Freeze writes**: suspend web/worker services in the Render dashboard (or put the app in maintenance mode) so no new writes land during the dump.
2. **Dump Render Postgres** using the External Database URL from the Render dashboard (requires SSL; never commit `*.dump` or save the URL to git):
   ```sh
   pg_dump "$RENDER_EXTERNAL_DATABASE_URL" \
     --format=custom --no-owner --no-privileges \
     --file=render.dump
   ```
   Check the archive with `pg_restore -l render.dump | head -30`.
3. **Restore over SSH** (`yoho app exec` does not forward stdin; `--clean --if-exists` handles tables created by the first deploy's `release_command`):
   ```sh
   ssh root@YOUR_SERVER \
     'docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --exit-on-error --clean --if-exists' \
     < render.dump
   ```
4. **Persistent Disks** (if any): archive the mounted directory via Render SSH (`ssh <service>@ssh.<region>.render.com 'tar -C /var/data -czf - .' > disk.tar.gz`), then extract into the target Yoho named volume on the Server while the owning Service is stopped:
   ```sh
   ssh root@YOUR_SERVER \
     'docker run --rm -i -v yoho-<app>-production_<vol>:/target alpine sh -eu -c "tar -xzf - -C /target"' \
     < disk.tar.gz
   ```
   Confirm file permissions/ownership match the container UID, then start the Service.
5. **Verify counts**: check row counts via `yoho app exec db -- psql -U postgres -d postgres -c '...'` against Render before switching traffic.

## 7. Cutover, rollback, and cleanup

1. Rehearse on a second Destination first when the App matters (no production domain, `proxy: {tunnel: null}` in `yoho.rehearsal.yml`, restored copy of data).
2. Configure production `x-yoho.proxy.hosts` (with `tls: true` for direct 80/443, or named Cloudflare Tunnel), run `yoho config check` and `yoho deploy`.
3. Switch DNS (A/AAAA to the Server IP, or CNAME to Cloudflare Tunnel) or update Tunnel routes (`yoho tunnel route --hostname HOST --to proxy`).
4. Verify live health URLs, `yoho proxy logs`, `yoho app logs`, `yoho doctor`, and `yoho backup run` + `yoho backup drill`.
5. **Rollback**: point DNS / Tunnel ingress back to Render and resume the Render services (they still hold the pre-freeze data). Stop the Yoho App if needed; never `down -v`.
6. **Cleanup**: delete local `*.dump` / `disk.tar.gz`, rotate third-party API secrets that lived in Render, run `yoho schedule install`, and delete Render services/databases only after several days of verified operation.
