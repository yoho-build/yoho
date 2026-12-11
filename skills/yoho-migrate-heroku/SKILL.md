---
name: yoho-migrate-heroku
description: Move a Heroku app (Procfile, buildpacks or Dockerfile, Heroku Postgres, Heroku Data for Redis/Valkey, Scheduler, and config vars) to Yoho on your own Server. Use when the user wants to migrate from Heroku, replace dynos and Procfile with Docker Compose and Yoho, dump Heroku Postgres with pg:backups or pg_dump, or cut Heroku dyno and add-on bills.
---

# Heroku to Yoho

Playbook for moving a Heroku app to Yoho on your own Server. It assumes the `yoho` skill (or `yoho --help`) for general commands; read `skills/yoho/references/config-reference.md` when editing `yoho.yml` and `x-yoho`.

Ground rules:

- Ask before changing the repo, the Server, DNS, Cloudflare, or Heroku. Inventory is read-only.
- Never print, echo, redirect, or commit secret values. `heroku config` prints values — never redirect it to a file or paste it into chat; inspect keys only (`heroku config -a <app> --json | jq -r 'keys[]'`).
- Never delete volumes or run `docker compose down -v`. Keep Heroku dynos/add-ons intact (put in maintenance mode during cutover) until Yoho is verified for several days.
- Never run `docker buildx history` on a Server.

## 1. Inventory (read-only)

Inspect the repository (`Procfile`, `app.json`, `runtime.txt`, `.tool-versions`, `Dockerfile`, `heroku.yml`) and run read-only Heroku CLI queries:

```sh
heroku info -a <app>
heroku ps -a <app>
heroku buildpacks -a <app>
heroku addons -a <app>
heroku domains -a <app>
heroku config -a <app> --json | jq -r 'keys[]'     # keys only, never values
heroku pg:info -a <app>
```

Record:

- Process types in `Procfile` (`web`, `worker`, `clock`, `release`).
- Buildpacks or container stack (`heroku stack -a <app>`).
- Add-ons: Heroku Postgres (version, extensions), Heroku Data for Redis/Key-Value, Heroku Scheduler jobs, logging drains, mail/monitoring add-ons (SendGrid, Postmark, Papertrail, Sentry).
- Custom domains, Automated Certificate Management (ACM), and DNS target (`*.herokudns.com`).
- Any code expecting Heroku's dynamic `$PORT`, `DYNO`, `HEROKU_SLUG_COMMIT`, or `postgres://` (vs `postgresql://`) URL scheme.

## 2. Map Heroku concepts to Yoho

| Heroku | Yoho |
| --- | --- |
| `Procfile` `web:` | Proxied Service (`x-yoho.proxy` with `hosts`, `port`, `health_path`, `tls: true`) |
| `Procfile` `worker:` / `clock:` | Non-proxied Services sharing the built image with each `command:` (restart stop-first on deploy) |
| `Procfile` `release:` | `x-yoho.release_command` (runs from the new image before Proxy cutover) |
| Buildpacks | Multi-stage `Dockerfile` built locally or on the Server (no registry required) |
| Config vars (`heroku config`) | Non-secret values in Compose `environment:`; secrets in 1Password/Bitwarden -> `.yoho/secrets` + `x-yoho.secrets` |
| Heroku Postgres | Postgres Stateful Service (`yoho init --template postgres`, `x-yoho.stateful: true`, `x-yoho.backup.dump`) |
| Heroku Data for Redis / Key-Value | Redis/Valkey Stateful Service (`yoho init --template redis`) |
| Heroku Scheduler | Dedicated worker/clock Service (e.g. Sidekiq/Celery Beat/Supercronic) or host systemd timer (Yoho Scheduled Jobs are for Backups only) |
| Automated Certificate Management (ACM) | `x-yoho.proxy.tls: true` (Let's Encrypt) or Cloudflare Tunnel |
| Review Apps | `yoho preview up --name pr-N` from GitHub Actions |
| Ephemeral dyno filesystem | Already container-friendly; add named volumes only for Stateful Services |

Be explicit about differences:
- Heroku sets `$PORT` dynamically; in Yoho set `PORT: "3000"` (or whatever port you prefer) in `environment:` and match `x-yoho.proxy.port: 3000`.
- Heroku Postgres requires TLS (`sslmode=require`) and uses a `postgres://` URL; inside Yoho's private Compose network, `db:5432` connects over the Docker bridge without public exposure (disable forced external SSL if the app hardcodes `sslmode=require` on `DATABASE_URL`).
- Replace `HEROKU_SLUG_COMMIT` / `HEROKU_RELEASE_VERSION` with `YOHO_VERSION` if the app reads them.

## 3. Replace buildpacks with a Dockerfile

If the app does not already have a `Dockerfile`:

1. Write a multi-stage `Dockerfile` matching the buildpack runtime versions (Ruby/Rails, Node.js, Python/Django/Flask, Go, Elixir/Phoenix):
   - Compile assets (e.g. `rails assets:precompile`, `npm run build`, `python manage.py collectstatic`) in the build stage.
   - Include `wget` or `curl` in the final image for the Compose healthcheck.
   - Do not bake secrets into the image; use `builder.secrets` + `RUN --mount=type=secret` only for build-time private registry tokens.
2. Add `.dockerignore` (`.git`, `node_modules`, `.env*`, `tmp`, `log`).
3. Verify the image starts locally with `docker build` and listens on `0.0.0.0:$PORT`.

## 4. Write compose.yaml, yoho.yml, and .yoho/secrets

1. Run `yoho init` (add `--template postgres,redis` as needed).
2. Pin Postgres major version to match `heroku pg:info` (`SHOW server_version;`). Set `x-yoho.stateful: true`, `restart: unless-stopped`, and `x-yoho.backup` (`dump`, `restore_dump`, `volumes`).
3. Map each `Procfile` entry to a Service (`web` with `x-yoho.proxy` and no `ports:` / `container_name:`, `worker` with its `command:`, `release:` into `web`'s `x-yoho.release_command`). Add `depends_on: {db: {condition: service_healthy}}`.
4. Move secret keys into 1Password/Bitwarden and reference them in `.yoho/secrets`. Use `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or a fresh alphanumeric password in the password manager for composed `DATABASE_URL`) rather than copying Heroku's database password. Add `secrets_as_env: true` on Services that read `os.Getenv`/`process.env`.
5. Configure `backups.targets` (local + encrypted off-Server) and `backups.jobs` in `yoho.yml`.
6. Run `yoho config check` and `yoho secrets list`.

## 5. First deploy while Heroku still serves

1. Deploy initially with a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}` and empty `proxy.hosts`) or a staging hostname so Heroku keeps serving live traffic.
2. Run `yoho setup --plan` (get user approval before `yoho setup`), `yoho plan`, `yoho deploy`, `yoho app ps`.
3. Verify `release_command`, `web` healthcheck, and `worker` startup against the empty database.

## 6. Migrate Heroku Postgres

1. **Freeze writes**:
   ```sh
   heroku maintenance:on -a <app>
   heroku ps:scale worker=0 -a <app>   # repeat for any clock/background dynos
   ```
2. **Capture and download the dump** (never commit `*.dump`):
   ```sh
   heroku pg:backups:capture -a <app>
   heroku pg:backups:download -a <app> -o heroku.dump
   ```
   (Alternatively, run `pg_dump` directly over the Heroku Postgres URL with `--format=custom --no-owner --no-privileges` if the database has extensions or schemas needing custom flags.) Verify the archive with `pg_restore -l heroku.dump | head -30`.
3. **Restore over SSH** (`yoho app exec` does not forward stdin; `--clean --if-exists` replaces tables created by the initial `release_command`):
   ```sh
   ssh root@YOUR_SERVER \
     'docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --exit-on-error --clean --if-exists' \
     < heroku.dump
   ```
4. **Verify counts**: compare table row counts via `yoho app exec db -- psql -U postgres -d postgres -c '...'` against Heroku (`heroku pg:psql -a <app>`) before switching traffic. Note `release_command` runs again on deploy and must be idempotent.

## 7. Cutover, rollback, and cleanup

1. Rehearse on a second Destination first when the App matters (`proxy: {tunnel: null}` in `yoho.rehearsal.yml`, restored copy of data, test-mode API keys).
2. Set production `x-yoho.proxy.hosts` (with `tls: true` for direct 80/443, or named Cloudflare Tunnel), run `yoho config check` and `yoho deploy`.
3. Switch DNS from `*.herokudns.com` to the Server IP (A/AAAA) or Cloudflare Tunnel CNAME (or `yoho tunnel route --hostname HOST --to proxy`).
4. Verify live health URLs, TLS certificates, worker jobs, `yoho proxy logs`, `yoho app logs`, `yoho doctor`, and `yoho backup run` + `yoho backup drill`.
5. **Rollback**: point DNS / Tunnel back to `*.herokudns.com`, run `heroku ps:scale worker=<n> -a <app>` and `heroku maintenance:off -a <app>`. Heroku Postgres still holds the pre-freeze data.
6. **Cleanup**: delete local `heroku.dump`, rotate third-party API secrets that were in `heroku config` (Stripe, SMTP, OAuth, S3), run `yoho schedule install`, and scale down/destroy Heroku dynos and add-ons only after several days of verified production traffic.
