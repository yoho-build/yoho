---
name: yoho-migrate-supabase
description: Move a Supabase project (Postgres, Auth, Storage, Realtime, Edge Functions) to Yoho on your own Server. Use when the user wants to migrate from Supabase Cloud, reduce Supabase compute or egress bills, decouple to plain Postgres plus RustFS or R2, or run self-hosted Supabase Docker Compose with Yoho. Covers path choice (decouple vs self-hosted stack), schema and RLS audit, direct-port pg_dump without pooler pitfalls, Storage S3 sync with rclone, secrets rotation, cutover, and rollback.
---

# Supabase to Yoho

Playbook for moving a Supabase Cloud project to Yoho on your own Server. It assumes the `yoho` skill (or `yoho --help`) for general commands; read `skills/yoho/references/config-reference.md` when editing `yoho.yml` and `x-yoho`.

Ground rules:

- Ask before changing the repo, the Server, DNS, or Supabase. Inventory is read-only.
- Never print, echo, redirect, or commit secret values (`service_role` key, `JWT_SECRET`, DB password, SMTP/OAuth secrets). Inspect names and lengths only.
- Never delete volumes or run `docker compose down -v`. Keep the Supabase Cloud project intact until the Yoho App is verified for several days.
- Never run `docker buildx history` on a Server.

## 1. Inventory and choose a migration path (read-only)

Inspect the app codebase and ask the user which Supabase features are actually used:

- **Database only**: `DATABASE_URL` / Prisma / Drizzle / SQLAlchemy / GORM connecting directly to Postgres, plus extensions (`SELECT extname, extversion FROM pg_extension;`).
- **Supabase Auth (`auth.*`)**: `@supabase/supabase-js` `supabase.auth.*`, OAuth providers, email templates, RLS policies calling `auth.uid()` / `auth.jwt()`.
- **PostgREST (`rest`)**: client-side `supabase.from(...)` queries directly from browser/mobile.
- **Storage (`storage.*`)**: `supabase.storage`, public/private buckets, image transformations.
- **Realtime**: Postgres Changes, Broadcast, Presence.
- **Edge Functions**: Deno functions under `supabase/functions/`.

Pick one of two paths with the user before writing any config:

| Path | Best when | What runs on Yoho |
| --- | --- | --- |
| **Path A: Decouple (recommended when feasible)** | App mainly uses Postgres (+ maybe Storage/Auth) and can move auth to app code or already uses server-side ORM | `postgres` Stateful Service (matching extensions) + `rustfs` or R2/B2 for Storage + your app Service. Simple, low RAM (~512 MiB–1 GiB), easy upgrades and Backups. |
| **Path B: Self-hosted Supabase Compose** | Browser/mobile clients depend heavily on PostgREST, GoTrue Auth, RLS, Storage API, or Realtime and cannot be rewritten now | Official Supabase self-hosted Compose services (`db`, `kong`, `auth`, `rest`, `realtime`, `storage`, `imgproxy`, `meta`, `studio`, `edge-runtime`) managed by Yoho. Needs at least 4–8 GiB RAM. |

## 2. Check Postgres version, extensions, and connection mode

On the Supabase project (ask the user to run or run against a read-only connection string from env, never logged):

1. Check exact Postgres major version (`SHOW server_version;`) and installed extensions (`SELECT extname, extversion FROM pg_extension;`).
2. Check whether `pgvector`, `postgis`, `pg_cron`, `pgsodium`, or `supabase_vault` are used.
   - For Path A: pick `postgres:<major>` (or `pgvector/pgvector:pg<major>` if `vector` is used; `postgis/postgis:<major>-3.5` if PostgREST/PostGIS is used).
   - For Path B: pin the exact `supabase/postgres:<tag>` image matching your Postgres major version.
3. **Critical connection pitfall**: Supabase provides three connection strings (Direct on port 5432, Supavisor Session mode on 5432, and Supavisor Transaction mode on 6543). Always use the **Direct connection** (or Session pooler if IPv6-only direct is unreachable from IPv4) for `pg_dump` — never Transaction mode on port 6543, which breaks `pg_dump` prepared statements and locks.

## 3. Configure Yoho (Path A vs Path B)

### Path A: Decouple to Postgres + object storage

1. Run `yoho init --template postgres` (add `,rustfs` for small self-hosted buckets up to ~50 GB; use Cloudflare R2, Backblaze B2, or S3 for larger or public buckets).
2. Pin the Postgres image to match Supabase's major version, keep `x-yoho.stateful: true`, `restart: unless-stopped`, `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or password manager ref if composing `DATABASE_URL` in `.yoho/secrets`), and configure `x-yoho.backup` (`dump` with `pg_dump -U postgres -Fc postgres` and `restore_dump` with `pg_restore`).
3. If your app has high concurrency (or still calls Postgres from serverless functions), add a `pgbouncer` Service on the Compose network in front of `db`.
4. Audit SQL for Supabase-only dependencies:
   - Replace `auth.uid()` / `auth.jwt()` RLS policies with app-level authorization or standard Postgres session variables (`current_setting('app.user_id', true)`).
   - If migrating users out of `auth.users`: `auth.users.encrypted_password` stores standard bcrypt hashes (`$2a$` / `$2b$`), which Better Auth, Auth.js, Devise, Django, and Go `bcrypt` can verify directly without forcing password resets.

### Path B: Self-hosted Supabase Docker Compose on Yoho

1. Start from Supabase's official `docker/docker-compose.yml` pinned to specific image tags (never `:latest`).
2. Adapt for Yoho:
   - Remove host `ports:` and `container_name:` from `kong` (the proxied gateway). Attach `x-yoho.proxy` to `kong` with `hosts: [api.example.com]`, `port: 8000`, `health_path` (e.g. `/auth/v1/health` or Kong status), and a Compose `healthcheck`.
   - Keep `studio` (Supabase Dashboard) **unproxied and unpublished** on public interfaces: bind `127.0.0.1:3000:3000` or reach it via SSH tunnel / Tailscale only.
   - Mark `db` and `storage` (if using local file backend) with `x-yoho.stateful: true` and `x-yoho.backup` (`dump`/`restore_dump` on `db`, `volumes` on `storage`).
   - Move every secret (`POSTGRES_PASSWORD`, `JWT_SECRET`, `ANON_KEY`, `SERVICE_ROLE_KEY`, `SECRET_KEY_BASE`, `VAULT_ENC_KEY`, `DASHBOARD_PASSWORD`, SMTP/OAuth secrets) out of `.env` into 1Password/Bitwarden and `.yoho/secrets`, declared per Service in `x-yoho.secrets` (`secrets_as_env: true` where upstream Supabase images expect env vars).
   - Generate fresh `POSTGRES_PASSWORD`, `JWT_SECRET`, `ANON_KEY`, and `SERVICE_ROLE_KEY` for the new Server; update clients to use the new `ANON_KEY` (or keep `JWT_SECRET` only if existing issued user JWTs must stay valid during cutover, then plan a rotation).
   - Keep `yoho.yml` Backups configured with an encrypted off-Server Target (`yoho-offsite-backup`) and a nightly schedule.

## 4. First deploy while Supabase Cloud still serves

1. Deploy to your Server with a Quick Tunnel or staging domain first (`yoho config check`, `yoho setup --plan`, `yoho plan`, `yoho deploy`, `yoho app ps`).
2. Confirm Postgres is healthy and the required extensions can be created (`yoho app exec db -- psql -U postgres -c 'CREATE EXTENSION IF NOT EXISTS vector;'`).

## 5. Migrate database and Storage

1. **Pre-sync Storage (online, before freeze)**:
   - Supabase Storage exposes an S3-compatible endpoint (`https://<project-ref>.storage.supabase.co/storage/v1/s3`, region from project settings, S3 Access Key generated in Supabase Storage settings).
   - Sync into Cloudflare R2 / B2 / S3 or `rustfs` with `rclone` using `RCLONE_CONFIG_*` environment variables (never argv):
     ```sh
     rclone sync supabase:<bucket> dst:<bucket> --checksum --progress
     rclone check supabase:<bucket> dst:<bucket>
     ```
2. **Freeze writes** (put the app in maintenance mode or stop workers).
3. **Dump Postgres** (never commit `*.dump`):
   - **Path A (app schemas only)**: dump only user schemas (`--schema=public`, plus any custom app schemas) so Supabase's internal `auth`, `storage`, `realtime`, `extensions`, and `supabase_admin` roles do not pollute plain Postgres:
     ```sh
     pg_dump "$SUPABASE_DIRECT_URL" \
       --format=custom --no-owner --no-privileges \
       --schema=public \
       --file=supabase-public.dump
     ```
     If migrating user accounts from `auth.users` into a new auth table, export the needed columns separately (CSV/SQL over a protected local file, deleted immediately after import).
   - **Path B (full self-hosted Supabase)**: dump `public`, `auth`, and `storage` (data-only or clean schema matching the target Supabase Postgres version — check Supabase's self-hosted migration docs for exact role/trigger handling, and inspect with `pg_restore -l` first):
     ```sh
     pg_dump "$SUPABASE_DIRECT_URL" \
       --format=custom --no-owner \
       --schema=public --schema=auth --schema=storage \
       --file=supabase-app.dump
     ```
4. **Restore over SSH** (`yoho app exec` does not forward stdin):
   ```sh
   ssh root@YOUR_SERVER \
     'docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --exit-on-error --clean --if-exists' \
     < supabase-public.dump
   ```
5. **Final Storage sync**: re-run `rclone sync ... --checksum` and require `rclone check` to report `0 differences found`.
6. **Verify**: compare table row counts between Supabase Cloud and the Yoho `db` Service (`yoho app exec db -- psql -U postgres -d postgres -c '\dt+'` and key `SELECT count(*)` checks).

## 6. Rehearse, cut over, and roll back

1. Rehearse on a `staging` or `rehearsal` Destination with a restored copy of the dump, test OAuth/SMTP credentials, and `proxy: {tunnel: null}` in `yoho.rehearsal.yml` so it never joins the production tunnel.
2. Cut over: update the app's `DATABASE_URL` / `SUPABASE_URL` (and Storage endpoint) to the Yoho Server, deploy (`yoho deploy`), and switch DNS or Cloudflare Tunnel routes.
3. Verify auth sign-in/sign-up, read/write queries, file uploads/downloads, `yoho app logs`, `yoho doctor`, and `yoho backup run` + `yoho backup drill`.
4. **Rollback**: Supabase Cloud still holds the pre-freeze database and Storage buckets as long as you did not modify or delete the project. Point the app's env/DNS back to Supabase Cloud to roll back; writes made on Yoho after cutover would need to be reconciled manually.
5. **Cleanup**: delete local `*.dump` files, rotate third-party API/OAuth/SMTP secrets that lived in Supabase, run `yoho schedule install`, and pause/delete the Supabase Cloud project only after several days of verified production traffic.
