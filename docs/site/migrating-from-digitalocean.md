# Migrating from DigitalOcean App Platform

Let your AI agent do it: the `yoho-migrate-digitalocean` skill (installed by `yoho skill install`, or [read it on GitHub](https://github.com/yoho-build/yoho/blob/main/skills/yoho-migrate-digitalocean/SKILL.md)) walks through converting `.do/app.yaml`, dumping DigitalOcean Managed Databases, keeping or moving Spaces buckets, cutover, and rollback.

## What maps where

| DigitalOcean App Platform | Yoho |
| --- | --- |
| `.do/app.yaml` App Spec | `compose.yaml` + `yoho.yml` |
| `services` (`http_port`, `health_check`) | Proxied Services (`x-yoho.proxy`: `hosts`, `port`, `health_path`, `tls: true`) |
| `ingress.rules` (`path.prefix`, `preserve_path_prefix`) | `x-yoho.proxy.path_prefixes` + `strip_path_prefix` (`false` when preserving the prefix) |
| `workers` | Non-proxied Services (restart stop-first on deploy) |
| `jobs` (`kind: PRE_DEPLOY`) | `x-yoho.release_command` |
| `jobs` (`kind: POST_DEPLOY`) | `.yoho/hooks/post-deploy` or an idempotent step in `release_command` |
| `static_sites` | Multi-stage `Dockerfile` ending in `nginx:alpine` or `caddy:alpine` behind `x-yoho.proxy` |
| `envs` (`type: GENERAL`) | Compose `environment:` |
| `envs` (`type: SECRET`, `RUN_TIME`) | `.yoho/secrets` (1Password/Bitwarden refs) + `x-yoho.secrets` |
| `envs` (`type: SECRET`, `BUILD_TIME`) | `builder.secrets` + `RUN --mount=type=secret` |
| Managed Postgres / MySQL / Valkey | Stateful Services (`yoho init --template postgres,redis`, `x-yoho.stateful: true`, `x-yoho.backup`) |
| DigitalOcean Spaces | Keep Spaces directly (S3-compatible) or `rclone sync` to R2 / B2 / `rustfs` ([Object storage](object-storage.md)) |
| DigitalOcean Container Registry (DOCR) | Optional — drop DOCR and let Yoho ship images directly over SSH ([Builds](builds.md)) |

### Phased option on DigitalOcean

If your Yoho Server is a DigitalOcean Droplet in the same VPC, you can migrate compute off App Platform first while keeping DigitalOcean Managed Postgres, then move the database onto Yoho (or onto a Hetzner Server) in a second step. App Platform Serverless Functions have no Yoho runtime; move them into routes on your app Service.

## 1. Inventory (read-only)

Inspect `.do/app.yaml` in the repo or fetch the spec without raw secrets:

```sh
doctl apps list
doctl apps spec get <app-id>
doctl databases list
```

Record components, ingress path prefixes, build settings, env var names (`GENERAL` vs `SECRET`, `BUILD_TIME` vs `RUN_TIME`), Managed Database engine versions and extensions, and Spaces buckets.

## 2. Containerize and write compose.yaml / yoho.yml

1. Write a multi-stage `Dockerfile` for any component that relied on App Platform buildpacks (include `wget` or `curl` for healthchecks and add `.dockerignore`).
2. Run `yoho init` (add `--template postgres,redis,rustfs` for datastores moving onto the Server).
3. Map `services` to proxied Services (no `ports:` or `container_name:`), `workers` to non-proxied Services, `PRE_DEPLOY` jobs to `x-yoho.release_command`, and bindable variables (`${db.DATABASE_URL}`, `${<svc>.PRIVATE_URL}`) to Compose Service names (`db:5432`, `<svc>:<port>`) and `.yoho/secrets`.
4. Pin Postgres/MySQL to match the Managed Database major version (`SHOW server_version;`). Use `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or a fresh password in 1Password/Bitwarden for composed `DATABASE_URL`).
5. Configure [Backups](backups.md) in `yoho.yml`, then run `yoho config check` and `yoho secrets list`.

## 3. Deploy first while App Platform still serves

Deploy using a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}`, empty `proxy.hosts`) or a staging domain so App Platform keeps serving live traffic:

```sh
yoho setup --plan
yoho plan
yoho deploy
yoho app ps
```

If moving objects off Spaces to R2, B2, or `rustfs`, run an initial online `rclone sync spaces:<bucket> dst:<bucket> --checksum --progress` using `RCLONE_CONFIG_*` environment variables (never argv).

## 4. Move Managed Databases (and Spaces if moving)

1. If Trusted Sources blocks your operator machine, temporarily add only your current IP to the Managed Database allowlist and remove it right after the dump.
2. **Freeze writes**: scale App Platform components down or enable maintenance mode.
3. **Dump Postgres** over the **direct** port 25060 (not PgBouncer transaction pool port 25061; never commit `*.dump`):
   ```sh
   pg_dump "$DO_POSTGRES_DIRECT_URL" \
     --format=custom --no-owner --no-privileges \
     --file=do-pg.dump
   ```
   Restore over SSH (`yoho app exec` does not forward stdin):
   ```sh
   ssh root@YOUR_SERVER \
     'docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --exit-on-error --clean --if-exists' \
     < do-pg.dump
   ```
   For MySQL, dump with `mysqldump --single-transaction --routines --triggers --set-gtid-purged=OFF` and restore over SSH without putting the password in argv.
4. Remove your temporary IP from Managed Database Trusted Sources.
5. If moving off Spaces, rerun `rclone sync ... --checksum` and require `rclone check` to report `0 differences found`.
6. Compare row counts against the Managed Database before switching traffic.

## 5. Rehearse, cut over, and roll back

- **Rehearse first** on a second Destination with a restored copy of the data and `proxy: {tunnel: null}` in `yoho.rehearsal.yml`.
- **Cut over**: set production `x-yoho.proxy.hosts`, run `yoho deploy`, and point DNS from `*.ondigitalocean.app` to the Server IP or [Cloudflare Tunnel](cloudflare-tunnel.md) (or `yoho tunnel route --hostname HOST --to proxy`).
- Verify live health URLs, path-prefix routes, `yoho proxy logs`, `yoho app logs`, `yoho doctor`, and `yoho backup drill`.
- **Roll back**: point DNS / Tunnel back to App Platform and restore component instance counts. The Managed Database still holds the pre-freeze data.
- **Clean up**: delete local dumps, rotate third-party secrets that lived in App Platform, run `yoho schedule install`, and delete the App Platform app, Managed Database, and DOCR images only after several days of clean production traffic.
