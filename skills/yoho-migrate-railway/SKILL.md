---
name: yoho-migrate-railway
description: Move a Railway project (web services, workers, Postgres, Redis, Volumes, and S3 Buckets) to Yoho on your own Server using `yoho migrate draft`, logical Postgres dumps, `rclone sync`, and one-shot Migration Cutover. Use when the user wants to migrate from Railway, replace Railway with Yoho, convert railway.json/railway.toml or an inventory JSON, or cut Railway hosting and egress bills.
---

# Railway to Yoho

Playbook for moving a Railway project to Yoho on your own Server. The full reference is `docs/site/migrating-from-railway.md` (https://yohobuild.com/migrating-from-railway/). It assumes the `yoho` skill (or `yoho --help`) for general commands; read `skills/yoho/references/config-reference.md` when editing `yoho.yml` and `x-yoho`.

Ground rules:

- Ask before changing the repo, the Server, DNS, Cloudflare, or Railway. Inventory is read-only.
- Never print, echo, redirect, or commit secret values. `railway variable list` prints values — read names on screen only and never redirect it to a file.
- Railway runs off the Yoho Server, so Yoho cannot `docker stop` Railway containers or reuse Railway volumes directly. Move Postgres via logical dump and Buckets via `rclone sync`.
- Never invent Railway CLI flags. Never delete volumes or run `docker compose down -v`. Never run `docker buildx history` on a Server.

## 1. Inventory (names only)

Gather from the Railway dashboard and repo:

- Services, start commands (`startCommand`), pre-deploy commands (`preDeployCommand`), healthcheck paths (`healthcheckPath`), ports, and build method (Dockerfile vs Nixpacks/Railpack).
- Environment variable *names* only (read on screen from the dashboard or `railway variable list`, never saved to disk). Distinguish non-secret config from secrets, and note any `${{Service.VAR}}` references.
- Databases (Postgres, Redis/Valkey, MySQL) and volume mounts (`railway volume list`, `railway volume browse /`). Note: Railway volume backups and point-in-time recovery restore only inside Railway.
- Railway Buckets (names and approximate sizes).
- Cron schedules (`cronSchedule`), replica counts (`numReplicas`), and custom domains.

Create a names-only inventory JSON (Yoho's format; see `examples/quickstart/railway/inventory.json` for the exact shape) or locate a service's deprecated `railway.json` / `railway.toml`. Yoho does not parse `.railway/railway.ts` and does not call the Railway CLI.

## 2. Draft compose.yaml and yoho.yml

Run `yoho migrate draft` (offline, never contacts Railway or a Server, refuses any secret values):

```sh
yoho migrate draft --from inventory.json --out /tmp/yoho-draft
# Or for a single service's railway.json / railway.toml:
yoho migrate draft --from railway.json --project <app> --service web --out /tmp/yoho-draft
```

What `yoho migrate draft` handles and what you finish by hand:

- Maps Railway Services to Compose Services, Postgres to `x-yoho.stateful: true` + `x-yoho.backup.dump` (no published ports), `healthcheckPath` to `healthcheck` + `x-yoho.proxy.health_path`, `preDeployCommand` to `x-yoho.release_command`, and `startCommand` to `command:`.
- Translates inventory `${{Service.VAR}}` references for private domains (`RAILWAY_PRIVATE_DOMAIN` -> Compose Service name), ports, Postgres connection vars, and composed `DATABASE_URL` lines in `.yoho/secrets`. Shared, unqualified, public-domain, TCP proxy, and unknown references are refused with a `secret_keys` hint.
- Maps `"buckets": [{"name", "size", "target"}]` (`rustfs` default up to 50 GiB, else `external` R2/B2/S3) and emits an `rclone` checklist.
- Drops `RAILWAY_*` variables. Does not convert Nixpacks/Railpack/Buildpacks (write a `Dockerfile` or pick an image), `cronSchedule` (use an app scheduler/worker or host systemd timer; Yoho Scheduled Jobs are for Backups), or `numReplicas`.
- Prints a **rotation checklist** (on stderr, or `migrate_rotation_checklist` with `--json`): treat every secret that lived at Railway as known to Railway and rotate it at the issuer before or right after cutover.

## 3. Secrets

1. Put secret references in `.yoho/secrets` (`KEY=$(op read op://...)` or `bw`). Never copy secret values into files, argv, or git.
2. When `DATABASE_URL` is not composed from a local password reference, let Yoho generate a fresh `POSTGRES_PASSWORD` on the Server via `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (do not copy Railway's password). When `DATABASE_URL` is composed in `.yoho/secrets`, store a new URL-safe password (alphanumeric) in 1Password/Bitwarden so unencoded interpolation works.
3. Verify without resolving secrets first (`yoho config check --offline`), then confirm keys and lengths with `yoho secrets list`.

## 4. First deploy while Railway still serves

1. Remove the drafted `migrate` block for the initial deploy so Railway keeps serving the live hostname. Use a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}` and empty `proxy.hosts`) or a staging hostname to verify.
2. Run:
   ```sh
   yoho config check --offline
   yoho setup --plan
   yoho plan
   yoho deploy
   yoho app ps
   ```
3. Postgres starts empty and the build happens with zero production downtime.
4. For buckets, run an initial online `rclone sync railway:<bucket> yoho:<bucket> --checksum --progress` using `RCLONE_CONFIG_*` environment variables (never argv).

## 5. Move Postgres and Buckets

1. **Freeze writes** in the Railway dashboard (stop writes / workers). Do not invent `railway scale` flags.
2. **Dump Postgres** (never commit `*.dump`, never save the tunnel password to a file):
   ```sh
   railway connect postgres --tunnel-only
   pg_dump "postgresql://postgres:<password>@localhost:<port>/railway" --format=custom --no-owner --file=backup.dump
   ```
   Or if public TCP proxy is enabled: `pg_dump "$DATABASE_PUBLIC_URL" --format=custom --no-owner --file=backup.dump`.
3. **Restore over SSH** (`yoho app exec` does not forward stdin; `--clean --if-exists` clears tables created by the initial `release_command`):
   ```sh
   ssh root@YOUR_SERVER \
     'docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --exit-on-error --clean --if-exists' \
     < backup.dump
   ```
4. **Final bucket sync**: re-run `rclone sync ... --checksum` and verify `rclone check` reports `0 differences found` (add `--download` for byte-by-byte verification of multipart objects).
5. **Verify counts**: compare key table row counts via `yoho app exec db -- psql -U postgres -d postgres -c '...'` against Railway before switching. Ensure `release_command` is idempotent because the switch deploy runs it again.

## 6. Rehearse and switch

1. For critical Apps, rehearse first on a `rehearsal` Destination with its own `servers`, no `migrate` block, `proxy: {tunnel: null}` in `yoho.rehearsal.yml` (so it never joins the live tunnel), restored copy of data, test-mode API keys, and side-effect Services replaced with `sleep`.
2. Put the drafted `migrate` block back in `yoho.yml` (`from: compose`, `stop.containers: [railway-<project>-<service>]`, no `claim`, and `migrate.tunnel` if routing via Cloudflare Tunnel with an API token that has Account > Cloudflare Tunnel > Edit).
3. Run the cutover (note `yoho deploy`, not `yoho apply`, because `apply` exits early when compose has no diff):
   ```sh
   yoho migrate plan --cutover-allow-empty
   yoho deploy --skip-build --cutover-allow-empty
   ```
4. For direct DNS (no tunnel), update the DNS record to the Server after health checks pass and enable ports 80/443 on `proxy`.
5. Verify public health URLs, `yoho proxy logs`, `yoho app ps`, `yoho doctor`, and `yoho backup run`.

## 7. Roll back and clean up

- **Roll back**: Railway still holds the pre-freeze data as long as you left it untouched. Run `yoho rollback --cutover` to stop the Yoho App containers (never `down -v`) and restore `tunnel_before` ingress (`--force` only if ingress changed since). For direct DNS, point the record back to Railway manually. Check `yoho migrate status`.
- **Clean up**: delete local `*.dump` files, finish rotating secrets at their issuers, install scheduled Backups (`yoho schedule install`), and keep Railway stopped (do not run `railway down` or delete the project) until Yoho has run cleanly for several days.
