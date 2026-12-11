# Migrating from Neon

Let your AI agent do it: the `yoho-migrate-neon` skill (installed by `yoho skill install`, or [read it on GitHub](https://github.com/yoho-build/yoho/blob/main/skills/yoho-migrate-neon/SKILL.md)) walks through inspecting Postgres versions and extensions, dumping over Neon's direct (non-pooler) endpoint, replacing `@neondatabase/serverless`, optional PgBouncer setup, cutover, and rollback.

This guide also applies to **Vercel Postgres** databases backed by Neon. If you are moving your frontend app off Vercel at the same time, pair it with [Migrating from Vercel](migrating-from-vercel.md).

## What maps where

| Neon | Yoho |
| --- | --- |
| Primary Neon branch (`main`) | Postgres Stateful Service (`yoho init --template postgres`, `x-yoho.stateful: true`, pinned major version) |
| `staging` / `dev` branches | Separate `staging` Destination (seed with `yoho backup restore latest --from production -d staging`) |
| Preview branches | [Preview environments](previews.md) (ephemeral Compose preview stack with its own DB volume) |
| Neon PgBouncer (`-pooler` URL) | Optional `pgbouncer` Service on the Compose network in front of `db:5432` |
| Scale-to-zero compute | Always-on Postgres container on a fixed-price Server (no cold-start latency) |
| Neon history / restore | [Backups & restore](backups.md) (local + off-Server encrypted Targets) + `yoho backup drill` |

### What changes operationally

- **Standard TCP Postgres driver.** `@neondatabase/serverless` talks to Neon's proprietary HTTP/WebSocket proxy. Switch your app to a standard TCP Postgres driver (`pg`, `postgres.js`, `prisma`, `drizzle-orm/node-postgres`, `pgx`, `psycopg`) before cutting over.
- **Snapshot Backups vs WAL PITR.** `yoho backup` runs scheduled logical dumps and volume Backups with verified restore drills (`yoho backup drill`). If you require second-by-second WAL PITR, pair it with WAL archiving (such as `pgBackRest` or `wal-g` to S3/R2).
- **Never publish port 5432 publicly.** Keep Postgres internal on the Compose network (`db:5432`). If an external service still needs remote access, reach it over Tailscale/WireGuard or an SSH tunnel — `"5432:5432"` bypasses UFW (`yoho config check` warns).

## 1. Inspect Neon over the direct endpoint

Connect read-only using Neon's **direct (non-`-pooler`)** connection string (often named `DATABASE_URL_UNPOOLED` or `DIRECT_URL`) and inspect version, extensions, and size:

```sql
SHOW server_version;
SELECT extname, extversion FROM pg_extension ORDER BY extname;
SELECT pg_size_pretty(pg_database_size(current_database()));
```

::: warning
Never run `pg_dump` through a Neon `-pooler` hostname. Transaction-mode PgBouncer breaks `pg_dump` locks and prepared statements. Always use the direct endpoint with `sslmode=require`.
:::

## 2. Configure Postgres (and optional PgBouncer) in Yoho

Run `yoho init --template postgres` and pick the Docker image that matches Neon's Postgres major version and installed extensions:

- Standard extensions (`pg_trgm`, `uuid-ossp`, `pgcrypto`, `citext`, `hstore`): `postgres:<major>` (for example `postgres:17`).
- `pgvector`: `pgvector/pgvector:pg<major>` (for example `pgvector/pgvector:pg17`).
- `postgis`: `postgis/postgis:<major>-3.5`.

In `compose.yaml`:

- Keep `x-yoho.stateful: true`, `restart: unless-stopped`, a named volume (`pgdata:/var/lib/postgresql/data`), a `pg_isready` healthcheck, and `x-yoho.backup` (`dump`, `restore_dump`, `verify`).
- Generate a fresh password with `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or store a new URL-safe alphanumeric password in 1Password/Bitwarden when composing `DATABASE_URL=postgres://postgres:${POSTGRES_PASSWORD}@db:5432/postgres` in `.yoho/secrets`). Never reuse Neon's `neondb_owner` password.
- If your app opens many short-lived connections, add a pinned `pgbouncer` Service (`POOL_MODE=transaction`) in front of `db:5432`, and keep migrations (`x-yoho.release_command`) pointed directly at `db:5432`.

Configure local and encrypted off-Server [Backups](backups.md) in `yoho.yml`, then run `yoho config check` and `yoho secrets list`.

## 3. Deploy and verify extensions while Neon still serves

```sh
yoho setup --plan
yoho plan
yoho deploy
yoho app ps
```

Confirm every extension your database uses is available before freezing writes:

```sh
yoho app exec db -- psql -U postgres -d postgres -c \
  "SELECT name, default_version FROM pg_available_extensions WHERE name IN ('vector', 'pg_trgm', 'uuid-ossp');"
```

## 4. Dump Neon and restore to Yoho

1. **Freeze writes**: enable maintenance mode and stop background workers.
2. **Dump from the direct endpoint** using a `pg_dump` binary of the same or newer major version as Neon (never commit `*.dump`):
   ```sh
   pg_dump "$NEON_DIRECT_URL" \
     --format=custom --no-owner --no-privileges \
     --file=neon.dump
   pg_restore -l neon.dump | head -40
   ```
   `--no-owner --no-privileges` cleanly strips Neon's `neondb_owner` role ownership.
3. **Restore over SSH** (`yoho app exec` does not forward stdin; `--clean --if-exists` handles tables created by an initial `release_command`):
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
   Compare table row counts and sequence values against Neon before reopening writes.

## 5. Rehearse, cut over, and roll back

- **Rehearse first** on a `staging` or `rehearsal` Destination with a restored copy of `neon.dump` to check queries, extensions, and `release_command`.
- **Cut over**: switch `DATABASE_URL` to `db:5432` (or `pgbouncer:5432`), run `yoho deploy`, reopen traffic, and verify `yoho app logs`, `yoho doctor`, `yoho backup run`, `yoho backup drill`, and `yoho schedule install`.
- **Roll back**: Neon keeps your pre-freeze data intact and auto-suspends while idle. Point the app back to Neon's connection string if needed (any writes made on Yoho after cutover must be reconciled manually).
- **Clean up**: delete local `neon.dump`, revoke Neon API keys in CI or Vercel, and delete the Neon project only after several days of verified production traffic and a passing `yoho backup drill`.
