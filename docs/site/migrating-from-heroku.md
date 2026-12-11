# Migrating from Heroku

Let your AI agent do it: the `yoho-migrate-heroku` skill (installed by `yoho skill install`, or [read it on GitHub](https://github.com/yoho-build/yoho/blob/main/skills/yoho-migrate-heroku/SKILL.md)) walks through converting `Procfile` and buildpacks, dumping Heroku Postgres, rotating config vars, cutover, and rollback.

## What maps where

| Heroku | Yoho |
| --- | --- |
| `Procfile` `web:` | Proxied Service (`x-yoho.proxy`: `hosts`, `port`, `health_path`, `tls: true`) |
| `Procfile` `worker:` / `clock:` | Non-proxied Services sharing the built image with each `command:` (restart stop-first) |
| `Procfile` `release:` | `x-yoho.release_command` (runs from the new image before Proxy cutover) |
| Buildpacks | Multi-stage `Dockerfile` built locally or on the Server (no registry required) |
| Config vars (`heroku config`) | Non-secret values in `environment:`; secrets in 1Password/Bitwarden -> `.yoho/secrets` + `x-yoho.secrets` |
| Heroku Postgres | Postgres Stateful Service (`yoho init --template postgres`, `x-yoho.stateful: true`, `x-yoho.backup`) |
| Heroku Data for Redis / Key-Value | Redis/Valkey Stateful Service (`yoho init --template redis`) |
| Heroku Scheduler | Dedicated worker/clock Service or host systemd timer (Yoho Scheduled Jobs are for Backups only) |
| Automated Certificate Management (ACM) | `x-yoho.proxy.tls: true` (Let's Encrypt) or [Cloudflare Tunnel](cloudflare-tunnel.md) |
| Review Apps | [Preview environments](previews.md) (`yoho preview up --name pr-N`) |

### Gotchas

- **Dynamic `$PORT`.** Heroku assigns `$PORT` dynamically; in Yoho set `PORT: "3000"` explicitly in `environment:` and match `x-yoho.proxy.port: 3000`.
- **Forced Postgres SSL.** Heroku Postgres requires `sslmode=require` over the public network. On Yoho's private Compose network, `db:5432` has no public port; drop hardcoded external SSL flags if your app refuses local non-TLS connections.
- **`postgres://` vs `postgresql://`.** Keep whichever scheme your driver expects when composing `DATABASE_URL` in `.yoho/secrets`.

## 1. Inventory (read-only)

Inspect `Procfile`, `app.json`, and run read-only Heroku CLI queries (never dump `heroku config` values to a file or chat):

```sh
heroku info -a <app>
heroku ps -a <app>
heroku buildpacks -a <app>
heroku addons -a <app>
heroku domains -a <app>
heroku config -a <app> --json | jq -r 'keys[]'     # keys only
heroku pg:info -a <app>
```

## 2. Replace buildpacks with a Dockerfile

If the repo does not already have a `Dockerfile`, write a multi-stage `Dockerfile` matching your buildpack runtime (Ruby/Rails, Node.js, Python, Go, Elixir):

- Precompile assets during the build stage.
- Include `wget` or `curl` in the final stage for the Compose healthcheck.
- Pass private build tokens via `builder.secrets` and `RUN --mount=type=secret`, never `ARG`.
- Add `.dockerignore` (`.git`, `node_modules`, `.env*`, `tmp`, `log`).

## 3. Write compose.yaml, yoho.yml, and .yoho/secrets

Run `yoho init` (add `--template postgres,redis` as needed):

- Map `Procfile` `web:` to a proxied Service (no `ports:` or `container_name:`), `worker:` / `clock:` to sibling Services with their commands, and `release:` to `x-yoho.release_command`.
- Pin Postgres to match `heroku pg:info` (`SHOW server_version;`). Use `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or a fresh alphanumeric password in 1Password/Bitwarden when composing `DATABASE_URL` in `.yoho/secrets`).
- Move secret keys into 1Password or Bitwarden, reference them in `.yoho/secrets`, and list them per Service in `x-yoho.secrets` (`secrets_as_env: true` if read via `os.Getenv`/`ENV`/`process.env`).
- Configure local and off-Server [Backups](backups.md) in `yoho.yml`, then run `yoho config check` and `yoho secrets list`.

## 4. Deploy first while Heroku still serves

Test on a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}`, empty `proxy.hosts`) or a staging domain so Heroku keeps serving live traffic:

```sh
yoho setup --plan
yoho plan
yoho deploy
yoho app ps
```

## 5. Move Heroku Postgres

1. **Freeze writes**:
   ```sh
   heroku maintenance:on -a <app>
   heroku ps:scale worker=0 -a <app>
   ```
2. **Capture and download the dump** (never commit `*.dump`):
   ```sh
   heroku pg:backups:capture -a <app>
   heroku pg:backups:download -a <app> -o heroku.dump
   pg_restore -l heroku.dump | head -30
   ```
3. **Restore over SSH** (`yoho app exec` does not forward stdin; `--clean --if-exists` replaces tables created by the first deploy's `release_command`):
   ```sh
   ssh root@YOUR_SERVER \
     'docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --exit-on-error --clean --if-exists' \
     < heroku.dump
   ```
4. Compare table counts against Heroku (`heroku pg:psql -a <app>`) before switching traffic.

## 6. Rehearse, cut over, and roll back

- **Rehearse first** on a second Destination with a restored copy of the dump and `proxy: {tunnel: null}` in `yoho.rehearsal.yml`.
- **Cut over**: set production `x-yoho.proxy.hosts`, run `yoho deploy`, and point DNS from `*.herokudns.com` to the Server IP (A/AAAA) or Cloudflare Tunnel (or `yoho tunnel route --hostname HOST --to proxy`).
- Verify live responses, workers, `yoho proxy logs`, `yoho app logs`, `yoho doctor`, and `yoho backup drill`.
- **Roll back**: point DNS / Tunnel back to `*.herokudns.com`, run `heroku ps:scale worker=<n> -a <app>`, and `heroku maintenance:off -a <app>`. Heroku Postgres still holds the pre-freeze data.
- **Clean up**: delete local `heroku.dump`, rotate third-party API secrets that lived in `heroku config`, run `yoho schedule install`, and scale down or delete Heroku dynos and add-ons only after several days of clean production operation.
