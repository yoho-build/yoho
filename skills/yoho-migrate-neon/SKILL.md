---
name: yoho-migrate-neon
description: Move a Neon serverless Postgres database (branches, PgBouncer pooler, extensions like pgvector, and compute-hour billing) to a Postgres Stateful Service managed by Yoho on your own Server. Use when the user wants to migrate from Neon (including Vercel Postgres backed by Neon), avoid Neon compute or storage bills, dump over a direct non-pooler endpoint, or replace Neon branches with Yoho Destinations and Backups.
---

# Neon to Yoho

Playbook for moving a Neon serverless Postgres database (including Vercel Postgres provisioned through Neon) to a Postgres Stateful Service managed by Yoho on your own Server. It assumes the `yoho` skill (or `yoho --help`) for general commands; read `skills/yoho/references/config-reference.md` when editing `yoho.yml` and `x-yoho`.

Ground rules:

- Ask before changing the repo, the Server, DNS, or Neon. Inventory is read-only.
- Never print, echo, redirect, or commit database passwords or connection strings (`DATABASE_URL`, `DATABASE_URL_UNPOOLED`). Inspect names only.
- Never delete volumes or run `docker compose down -v`. Keep the Neon project intact (it scales to zero when idle) until the Yoho database is verified for several days.
- Never run `docker buildx history` on a Server.

## 1. Inventory (read-only)

Connect read-only using Neon's **direct (non-pooler)** URL (hostname does **not** contain `-pooler`; often `DATABASE_URL_UNPOOLED` or `DIRECT_URL`) and inspect:

```sql
SHOW server_version;
SELECT extname, extversion FROM pg_extension ORDER BY extname;
SELECT pg_size_pretty(pg_database_size(current_database()));
SELECT nspname FROM pg_namespace WHERE nspname NOT LIKE 'pg_%' AND nspname <> 'information_schema';
```

Record:

- Exact Postgres major version (e.g. 16 or 17) and database name/user.
- Every installed extension (`vector` / `pgvector`, `postgis`, `pg_trgm`, `citext`, `uuid-ossp`, `pgcrypto`, `pg_stat_statements`, etc.).
- Total database size (size the Server disk for at least 3x–4x DB size to leave room for indexes, WAL, dump staging, and local Backup archives).
- Connection pattern:
  - Moving the app onto the same Yoho Server too (recommended; pairs with `yoho-migrate-vercel` / `yoho-migrate-netlify` / `yoho-migrate-render`).
  - Or keeping an external serverless app connecting over the internet/Tailscale (requires TLS + PgBouncer or WireGuard/Tailscale; do NOT expose raw port `5432:5432` to the public internet).
- Whether the app uses Neon's serverless HTTP/WebSocket driver (`@neondatabase/serverless`). **Important**: `@neondatabase/serverless` talks to Neon's proprietary WebSocket/HTTP proxy — switch to standard TCP Postgres (`pg`, `postgres.js`, `prisma`, `drizzle-orm/node-postgres`, `pgx`, `psycopg`) before deploying to Yoho!
- Neon branches in use (`main`, `staging`, preview branches).

## 2. Map Neon concepts to Yoho

| Neon | Yoho |
| --- | --- |
| Primary Neon branch (`main`) | Postgres Stateful Service (`x-yoho.stateful: true`, pinned major version) on `production` Destination |
| Neon `staging` / `dev` branches | Separate `staging` Destination (seed from production with `yoho backup restore latest --from production -d staging`) |
| Preview branches | `yoho preview` (ephemeral Compose preview stack with its own DB volume) |
| Neon PgBouncer (`-pooler` URL) | Optional `pgbouncer` Service in `compose.yaml` in front of `db:5432` when connection counts are high |
| Scale-to-zero compute | Always-on Postgres container on a fixed-price Server (zero cold-start latency) |
| Neon history / restore | `yoho backup` (scheduled logical `pg_dump` + volume Backups to local + off-Server encrypted Target) + `yoho backup drill` |

Be explicit about differences:
- `yoho backup` gives scheduled point-in-time snapshots (hourly/nightly) with automated restore drills (`yoho backup drill`), not continuous second-by-second WAL PITR unless you also add WAL archiving (e.g. `pgBackRest` or `wal-g` to S3/R2).
- Standard Postgres on Yoho does not support `@neondatabase/serverless` HTTP/WebSocket transport; migrate database clients to standard `postgresql://` TCP connections.

## 3. Configure Postgres (and optional PgBouncer) in Yoho

1. Run `yoho init --template postgres` (or add the `db` Service to your existing `compose.yaml`).
2. Pick the matching Docker image for your Neon Postgres major version and extensions:
   - Standard extensions (`pg_trgm`, `uuid-ossp`, `pgcrypto`, `citext`, `hstore`): `postgres:<major>` (e.g. `postgres:17`).
   - `pgvector`: `pgvector/pgvector:pg<major>` (e.g. `pgvector/pgvector:pg17`).
   - `postgis`: `postgis/postgis:<major>-3.5`.
3. Configure the `db` Service:
   - `x-yoho.stateful: true`, `restart: unless-stopped`, named volume `pgdata:/var/lib/postgresql/data`, healthcheck (`pg_isready -U postgres`).
   - No public `ports:` (`"5432:5432"` bypasses UFW; `yoho config check` warns). Services on the same App reach it at `db:5432`. For local admin access, use `yoho app exec db -- psql ...` or an SSH tunnel to `127.0.0.1:5432` if bound to loopback.
   - `x-yoho.backup` with `dump: ["pg_dump", "-U", "postgres", "-Fc", "postgres"]`, `restore_dump: ["pg_restore", "-U", "postgres", "-d", "postgres", "--clean", "--if-exists", "--no-owner"]`, and `verify`.
   - Generate a fresh password with `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or store a new URL-safe alphanumeric password in 1Password/Bitwarden when composing `DATABASE_URL=postgres://postgres:${POSTGRES_PASSWORD}@db:5432/postgres` in `.yoho/secrets`). Never reuse Neon's `neondb_owner` password.
4. If the app opens many short-lived connections, add a `pgbouncer` Service (`edoburu/pgbouncer` or `bitnamilegacy/pgbouncer` pinned by tag) with `POOL_MODE=transaction` pointing at `db:5432`, and point `web` at `pgbouncer:5432` (keep migrations / `release_command` pointed directly at `db:5432`).
5. Configure `backups.targets` (local + encrypted off-Server via `yoho-offsite-backup`) and `backups.jobs` in `yoho.yml`.
6. Run `yoho config check` and `yoho secrets list`.

## 4. First deploy and extension check while Neon still serves

1. Deploy the `db` Service (and app on Quick Tunnel or staging if migrating together):
   ```sh
   yoho setup --plan
   yoho plan
   yoho deploy
   yoho app ps
   ```
2. Verify that every required extension is available in the chosen image before freezing writes:
   ```sh
   yoho app exec db -- psql -U postgres -d postgres -c "SELECT name, default_version FROM pg_available_extensions WHERE name IN ('vector', 'pg_trgm', 'uuid-ossp');"
   ```

## 5. Dump Neon and restore to Yoho

1. **Freeze writes**: put the app in maintenance mode and stop background workers/cron jobs.
2. **Dump from Neon's direct (non-`-pooler`) endpoint** using a `pg_dump` binary of the **same or newer** major version as Neon (never commit `*.dump`):
   ```sh
   # Confirm host does NOT contain -pooler; sslmode=require is required by Neon.
   pg_dump "$NEON_DIRECT_URL" \
     --format=custom --no-owner --no-privileges \
     --file=neon.dump
   ```
   Inspect the table of contents: `pg_restore -l neon.dump | head -40`.
   If Neon had Neon-internal extensions or roles referenced in the dump, `--no-owner --no-privileges` strips `neondb_owner` ownership cleanly.
3. **Restore over SSH** (`yoho app exec` does not forward stdin; `--clean --if-exists` replaces any tables created by an initial `release_command`):
   ```sh
   ssh root@YOUR_SERVER \
     'docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --no-privileges --exit-on-error --clean --if-exists' \
     < neon.dump
   ```
4. **Analyze and verify**:
   ```sh
   yoho app exec db -- psql -U postgres -d postgres -c 'ANALYZE;'
   yoho app exec db -- psql -U postgres -d postgres -c '\dt+'
   ```
   Compare row counts on critical tables and verify sequence values (`last_value`) match Neon so inserts do not hit duplicate primary key errors.

## 6. Cutover, rollback, and cleanup

1. Rehearse on a `staging` or `rehearsal` Destination with a restored copy of `neon.dump` first to verify app queries, migrations (`release_command`), and extension behavior.
2. Point the app's `DATABASE_URL` at `db:5432` (or `pgbouncer:5432`), deploy (`yoho deploy`), and reopen traffic / switch DNS.
3. Verify read/write endpoints, background jobs, `yoho app logs`, `yoho doctor`, `yoho backup run`, `yoho backup drill`, and `yoho schedule install`.
4. **Rollback**: Neon still holds the exact pre-freeze database and auto-suspends without losing data. Point the app back to Neon's connection string if needed (any writes made on Yoho after cutover would need manual reconciliation).
5. **Cleanup**: delete local `neon.dump`, revoke/rotate any Neon API keys stored in CI or Vercel, and delete the Neon project only after several days of verified production operation and at least one passing `yoho backup drill`.
