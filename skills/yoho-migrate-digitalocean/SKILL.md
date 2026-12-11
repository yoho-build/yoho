---
name: yoho-migrate-digitalocean
description: Move a DigitalOcean App Platform app (.do/app.yaml App Spec, Services, Workers, Jobs, Static Sites, Managed Postgres/Valkey/MySQL, and Spaces) to Yoho on your own Server (including a DigitalOcean Droplet or Hetzner Server). Use when the user wants to migrate from DigitalOcean App Platform, convert app.yaml to compose.yaml and yoho.yml, dump DO Managed Databases, or cut App Platform and DOCR bills.
---

# DigitalOcean App Platform to Yoho

Playbook for moving an app from DigitalOcean App Platform to Yoho on your own Server (a Droplet, Hetzner Server, or any Linux SSH Server). It assumes the `yoho` skill (or `yoho --help`) for general commands; read `skills/yoho/references/config-reference.md` when editing `yoho.yml` and `x-yoho`.

Ground rules:

- Ask before changing the repo, the Server, DNS, Cloudflare, or DigitalOcean. Inventory is read-only.
- Never print, echo, redirect, or commit secret values. `doctl apps spec get <id>` redacts `type: SECRET` values (`EV[...]`), which is safe for inspecting names, but verify before saving to disk and never print raw DB passwords or Spaces keys.
- Never delete volumes or run `docker compose down -v`. Keep the App Platform app and Managed Database intact until Yoho is verified for several days.
- Never run `docker buildx history` on a Server.

## 1. Inventory (read-only)

Inspect `.do/app.yaml` in the repo or export the current App Spec (read-only):

```sh
doctl apps list
doctl apps spec get <app-id>       # check that SECRET env values are redacted; never save raw secrets
doctl databases list
```

Record:

- Components: `services` (HTTP), `workers` (background), `jobs` (`kind: PRE_DEPLOY`, `POST_DEPLOY`, `FAILED_DEPLOY`), `static_sites` (`output_dir`, `catchall_document`), and `functions` (Serverless Functions).
- Ingress rules (`ingress.rules` with `match.path.prefix` and `preserve_path_prefix`).
- Build config: `dockerfile_path`, `source_dir`, buildpack `build_command`/`run_command`, or DOCR container images (`image.registry_type: DOCR`).
- Environment variables (`envs`): distinguish `type: GENERAL` vs `type: SECRET`, and `scope: BUILD_TIME` vs `RUN_TIME` vs `RUN_AND_BUILD_TIME`. Note App Platform bindable variables such as `${db.DATABASE_URL}` or `${APP_URL}`.
- Databases: Managed PostgreSQL, Managed MySQL, Managed Valkey/Redis (engine version, extensions, Trusted Sources firewall rules).
- Storage: DigitalOcean Spaces buckets (already S3-compatible).
- Domains and CORS/routing rules.

## 2. Map DigitalOcean App Platform concepts to Yoho

| DigitalOcean App Platform | Yoho |
| --- | --- |
| `.do/app.yaml` App Spec | `compose.yaml` + `yoho.yml` |
| `services` (`http_port`, `health_check`) | Proxied Compose Services (`x-yoho.proxy`: `hosts`, `port`, `health_path`, `tls: true`) |
| `ingress.rules` (`path.prefix`, `preserve_path_prefix`) | `x-yoho.proxy.path_prefixes` + `strip_path_prefix` (`false` when `preserve_path_prefix: true`) |
| `workers` | Non-proxied Compose Services (restart stop-first on deploy) |
| `jobs` (`kind: PRE_DEPLOY`) | `x-yoho.release_command` (runs from the new image before Proxy cutover) |
| `jobs` (`kind: POST_DEPLOY`) | `.yoho/hooks/post-deploy` or an idempotent step in `release_command` |
| `static_sites` | Multi-stage Dockerfile ending in `nginx:alpine` or `caddy:alpine` behind `x-yoho.proxy` |
| `envs` (`type: GENERAL`) | Compose `environment:` |
| `envs` (`type: SECRET`, `RUN_TIME`) | `.yoho/secrets` (1Password/Bitwarden refs) + `x-yoho.secrets` |
| `envs` (`type: SECRET`, `BUILD_TIME`) | `builder.secrets` + `RUN --mount=type=secret` in Dockerfile |
| Managed Postgres / MySQL / Valkey | Stateful Services (`yoho init --template postgres,redis`, `x-yoho.stateful: true`, `x-yoho.backup`) |
| DigitalOcean Spaces | Keep Spaces directly (S3-compatible, credentials in `.yoho/secrets`) or `rclone sync` to Cloudflare R2 / B2 / `rustfs` |
| DigitalOcean Container Registry (DOCR) | Optional — drop DOCR and let Yoho build and ship images directly over SSH |

Be explicit about differences:
- App Platform `functions` (DigitalOcean Serverless Functions) have no Yoho runtime; move them into HTTP routes on your app Service or a small backend Service.
- DigitalOcean Managed Databases enforce Trusted Sources (IP allowlist) and TLS (`sslmode=require`). Inside Yoho's private Compose network, `db:5432` has no public port; remove hardcoded external SSL flags if migrating the DB onto the Server.
- You can migrate in two phases if preferred: move compute off App Platform to Yoho first while keeping DO Managed Postgres (if moving onto a Droplet in the same VPC), then migrate Postgres onto Yoho in phase 2.

## 3. Containerize and write compose.yaml / yoho.yml

1. If any component used App Platform buildpacks instead of `dockerfile_path`, write a multi-stage `Dockerfile` matching `build_command` and `run_command`, including `wget` or `curl` for healthchecks, and add `.dockerignore`.
2. Run `yoho init` (plus `--template postgres,redis,rustfs` for any datastores you are moving onto the Server).
3. Translate `.do/app.yaml` into `compose.yaml`:
   - Each `services` entry gets `x-yoho.proxy` (`hosts`, `port` from `http_port`, `health_path`, `path_prefixes` / `strip_path_prefix`, `tls: true` unless behind Cloudflare Tunnel), a Compose `healthcheck`, `restart: unless-stopped`, and no `ports:` or `container_name:`.
   - `PRE_DEPLOY` job command goes into `x-yoho.release_command` on the Service that owns migrations.
   - Replace `${db.DATABASE_URL}`, `${redis.DATABASE_URL}`, and `${<svc>.PRIVATE_URL}` bindings with Compose Service names (`db:5432`, `redis:6379`, `<svc>:<port>`) and `.yoho/secrets` references.
   - Pin Postgres/MySQL major versions to match the Managed Database (`SHOW server_version;`). Use `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or a fresh password in 1Password/Bitwarden for composed `DATABASE_URL`).
4. Configure `yoho.yml` with `servers`, `destinations.production`, `backups.targets`, and `backups.jobs`.
5. Run `yoho config check` and `yoho secrets list`.

## 4. First deploy while App Platform still serves

1. Deploy first with a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}` and empty `proxy.hosts`) or a staging hostname so App Platform keeps serving live traffic.
2. Run `yoho setup --plan` (get user approval before `yoho setup`), `yoho plan`, `yoho deploy`, `yoho app ps`.
3. If moving Spaces to R2/B2/`rustfs`, run an initial online `rclone sync spaces:<bucket> dst:<bucket> --checksum --progress` using `RCLONE_CONFIG_*` env vars (never argv).

## 5. Migrate Managed Databases (and Spaces if moving)

1. **Allow temporary dump access**: if Trusted Sources blocks your operator machine, temporarily add only your current IP to the Managed Database's Trusted Sources, and plan to remove it immediately after the dump.
2. **Freeze writes**: scale App Platform components down or enable maintenance mode so no writes land during the dump.
3. **Dump the database** (never commit `*.dump` or `*.sql`):
   - **Postgres** (use the **direct** connection pool/host on port 25060, NOT PgBouncer transaction pool port 25061):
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
   - **MySQL**:
     ```sh
     mysqldump --single-transaction --routines --triggers --set-gtid-purged=OFF \
       -h <host> -P 25060 -u <user> -p <db> > do-mysql.sql
     ```
     Restore over SSH via `docker compose -p yoho-<app>-production exec -T db mysql -u root -p... <db> < do-mysql.sql` (pass the password over a root-only defaults file or env inside the container, never argv on a shared host).
4. **Remove your temporary IP** from Managed Database Trusted Sources.
5. **Final Spaces sync** (if moving off Spaces): re-run `rclone sync ... --checksum` and verify `rclone check` reports `0 differences found`.
6. **Verify counts**: check row counts against the Managed Database before switching traffic.

## 6. Cutover, rollback, and cleanup

1. Rehearse on a second Destination first when the App matters (`proxy: {tunnel: null}` in `yoho.rehearsal.yml`, restored copy of data).
2. Set production `x-yoho.proxy.hosts`, run `yoho config check` and `yoho deploy`.
3. Switch DNS from `*.ondigitalocean.app` to the Server IP (A/AAAA) or Cloudflare Tunnel CNAME (or `yoho tunnel route --hostname HOST --to proxy`).
4. Verify live health URLs, path-prefix routing, `yoho proxy logs`, `yoho app logs`, `yoho doctor`, and `yoho backup run` + `yoho backup drill`.
5. **Rollback**: point DNS / Tunnel back to App Platform and restore component instance counts. The Managed Database still holds the pre-freeze data.
6. **Cleanup**: delete local dumps, rotate third-party secrets that lived in App Platform, run `yoho schedule install`, and destroy the App Platform app, Managed Database, and DOCR images only after several days of verified production traffic.
