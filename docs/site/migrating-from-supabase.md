# Migrating from Supabase

Let your AI agent do it: the `yoho-migrate-supabase` skill (installed by `yoho skill install`, or [read it on GitHub](https://github.com/yoho-build/yoho/blob/main/skills/yoho-migrate-supabase/SKILL.md)) walks through choosing between decoupling and self-hosted Supabase, checking extensions, dumping Postgres safely without pooler pitfalls, syncing Storage with `rclone`, cutover, and rollback.

## Choose a migration path

Before writing config, decide which Supabase features your app actually depends on:

| Path | Best when | What runs on Yoho |
| --- | --- | --- |
| **Path A: Decouple (recommended when feasible)** | Your app connects via ORM/SQL (`DATABASE_URL`) and only needs Postgres (plus optional object storage and app-side auth) | A pinned `postgres` Stateful Service + `rustfs` or Cloudflare R2/B2 for Storage + your app Service. Low RAM (~512 MiB–1 GiB), simple upgrades, and straightforward Backups. |
| **Path B: Self-hosted Supabase Compose** | Browser or mobile clients rely heavily on PostgREST (`supabase.from`), GoTrue Auth, RLS `auth.uid()`, Realtime, or Supabase Storage API | Supabase's official self-hosted Compose stack (`db`, `kong`, `auth`, `rest`, `realtime`, `storage`, `meta`, `studio`, `edge-runtime`) deployed by Yoho. Plan at least 4–8 GiB RAM. |

## What maps where

| Supabase Cloud | Yoho (Path A: Decouple) | Yoho (Path B: Self-hosted) |
| --- | --- | --- |
| Managed Postgres | `yoho init --template postgres` (or `pgvector/pgvector:pg<major>`) | `supabase/postgres:<tag>` Stateful Service |
| Supavisor pooler | Direct `db:5432` on Compose network, or a `pgbouncer` Service | Included pooler / direct Compose network |
| Supabase Storage | Cloudflare R2 / B2 / S3 or `rustfs` ([Object storage](object-storage.md)) | Supabase `storage` Service + volume or S3 backend |
| Supabase Auth | App-layer auth (Better Auth, Auth.js, Lucia, framework auth) | `auth` (GoTrue) Service |
| PostgREST / Realtime / Edge Functions | App API routes / WebSockets / worker Service | `rest`, `realtime`, `edge-runtime` Services behind `kong` |
| Daily backups / PITR | [Backups & restore](backups.md) + `yoho backup drill` | [Backups & restore](backups.md) + `yoho backup drill` |

::: info
`yoho backup` takes scheduled snapshots (logical `pg_dump` and volume archives) with automated restore drills (`yoho backup drill`). It is not continuous second-by-second WAL PITR unless you add WAL archiving alongside it.
:::

## 1. Check Postgres version and extensions

Connect read-only to Supabase using the **Direct connection** string on port 5432 (or Supavisor Session mode on 5432 if your machine has no IPv6 — never Transaction mode on port 6543):

```sql
SHOW server_version;
SELECT extname, extversion FROM pg_extension ORDER BY extname;
```

Pick the matching target image:

- Plain Postgres: `postgres:<major>` (e.g. `postgres:17`).
- `pgvector` enabled: `pgvector/pgvector:pg<major>`.
- `postgis` enabled: `postgis/postgis:<major>-3.5`.
- Path B: pin the exact `supabase/postgres:<tag>` matching your major version.

## 2. Configure Yoho

### Path A: Decouple to Postgres and object storage

Run `yoho init --template postgres` (add `,rustfs` for small self-hosted buckets up to ~50 GB, or use Cloudflare R2 / Backblaze B2 for larger or public buckets).

- Keep `x-yoho.stateful: true`, `restart: unless-stopped`, and `x-yoho.backup` (`dump`, `restore_dump`, `volumes`).
- Generate a fresh `POSTGRES_PASSWORD` on the Server with `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or store a new alphanumeric password in 1Password/Bitwarden when composing `DATABASE_URL` in `.yoho/secrets`). Never copy Supabase's database password.
- If migrating users out of `auth.users`: `auth.users.encrypted_password` stores standard bcrypt hashes (`$2a$` / `$2b$`), so app-side auth libraries can verify existing passwords without forcing user resets.
- Replace RLS policies referencing `auth.uid()` / `auth.jwt()` with application authorization or Postgres session settings.

### Path B: Self-hosted Supabase Compose

Start from Supabase's official self-hosted `docker-compose.yml` with pinned image tags:

- Attach `x-yoho.proxy` to `kong` (`port: 8000`, `hosts: [api.example.com]`, `tls: true` or Cloudflare Tunnel) and remove host `ports:` and `container_name:` from `kong`.
- Never expose `studio` on a public interface: bind `127.0.0.1:3000:3000` and reach it over SSH tunnel or Tailscale.
- Mark `db` (and local `storage` if not backed by S3/R2) `x-yoho.stateful: true` with `x-yoho.backup`.
- Move every secret (`POSTGRES_PASSWORD`, `JWT_SECRET`, `ANON_KEY`, `SERVICE_ROLE_KEY`, `SECRET_KEY_BASE`, `VAULT_ENC_KEY`, OAuth/SMTP keys) into 1Password or Bitwarden, reference them in `.yoho/secrets`, and list per-Service keys in `x-yoho.secrets` (`secrets_as_env: true` where upstream Supabase images read env vars).

## 3. First deploy while Supabase Cloud still serves

Deploy to a staging hostname or Quick Tunnel first so Supabase Cloud keeps serving production traffic:

```sh
yoho config check
yoho setup --plan
yoho plan
yoho deploy
yoho app ps
```

Confirm required extensions can be loaded on the new `db` Service before freezing writes.

## 4. Migrate Postgres and Storage

1. **Pre-sync Storage online.** Supabase Storage exposes an S3-compatible endpoint (`https://<project-ref>.storage.supabase.co/storage/v1/s3`). Configure `rclone` through `RCLONE_CONFIG_*` environment variables (never argv; see [Object storage](object-storage.md#moving-data-in)):
   ```sh
   rclone sync supabase:<bucket> dst:<bucket> --checksum --progress
   rclone check supabase:<bucket> dst:<bucket>
   ```
2. **Freeze writes** (enable maintenance mode and stop workers).
3. **Dump Postgres** over the Direct / Session port 5432 endpoint (never Transaction pooler port 6543, and never commit `*.dump`):
   - **Path A (app schemas only)**: exclude Supabase's internal `auth`, `storage`, `realtime`, and `supabase_admin` ownership so they do not clutter plain Postgres:
     ```sh
     pg_dump "$SUPABASE_DIRECT_URL" \
       --format=custom --no-owner --no-privileges \
       --schema=public \
       --file=supabase-public.dump
     ```
   - **Path B (self-hosted Supabase)**: dump `public`, `auth`, and `storage` and inspect with `pg_restore -l` before restoring:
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
5. **Final Storage sync**: rerun `rclone sync ... --checksum` and require `rclone check` to report `0 differences found`.
6. **Verify counts**: compare table counts between Supabase Cloud and `yoho app exec db -- psql -U postgres -d postgres -c '\dt+'`.

## 5. Rehearse, cut over, and roll back

- **Rehearse first** on a second Destination with a restored copy of the dump, test OAuth/SMTP keys, and `proxy: {tunnel: null}` in `yoho.rehearsal.yml` so it never joins a live tunnel.
- **Cut over**: point the app at the Yoho database / self-hosted gateway and new Storage endpoint, deploy (`yoho deploy`), switch DNS or Cloudflare Tunnel routes, and verify sign-in, queries, uploads, `yoho doctor`, and `yoho backup drill`.
- **Roll back**: Supabase Cloud still holds the pre-freeze database and Storage objects. Point your app config / DNS back to Supabase Cloud to restore service (writes made on Yoho after cutover must be reconciled manually).
- **Clean up**: delete local `*.dump` files, rotate third-party OAuth/SMTP/API secrets that lived in Supabase, install nightly Backups (`yoho schedule install`), and pause or delete the Supabase Cloud project only after several days of clean production operation.
