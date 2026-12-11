# Migrating from Google Cloud Run

Let your AI agent do it: the `yoho-migrate-cloud-run` skill (installed by `yoho skill install`, or [read it on GitHub](https://github.com/yoho-build/yoho/blob/main/skills/yoho-migrate-cloud-run/SKILL.md)) walks through inspecting Cloud Run services and jobs, mapping Secret Manager, dumping Cloud SQL over `cloud-sql-proxy`, syncing GCS buckets, cutover, and rollback.

## What maps where

| Google Cloud Run / GCP | Yoho |
| --- | --- |
| Cloud Run Service | Proxied Compose Service (`x-yoho.proxy`: `hosts`, `port`, `health_path`, `response_timeout`, `tls: true`) |
| Cloud Run Job (migrations) | `x-yoho.release_command` (runs from the new image before Proxy cutover) |
| Cloud Run Job (scheduled) + Cloud Scheduler | Dedicated worker/scheduler Service or host systemd timer (Yoho Scheduled Jobs are for Backups only) |
| Artifact Registry | Optional — drop the registry and let Yoho ship images over SSH ([Builds](builds.md)), or keep `registry:` |
| Secret Manager (env or mounted files) | `.yoho/secrets` (1Password/Bitwarden refs) + `x-yoho.secrets` (`/run/secrets/<NAME>` by default, or `secrets_as_env: true`) |
| Cloud SQL (Postgres / MySQL) | Stateful Service (`yoho init --template postgres`, `x-yoho.stateful: true`, `x-yoho.backup`) |
| Memorystore (Redis) | Redis/Valkey Stateful Service (`yoho init --template redis`) |
| Cloud Storage (GCS) | Cloudflare R2, Backblaze B2, S3, or `rustfs` ([Object storage](object-storage.md)), synced with `rclone` |
| External HTTPS LB / Cloud Armor | Cloudflare proxy or [Cloudflare Tunnel](cloudflare-tunnel.md) + kamal-proxy |

### What changes operationally

- **Always-on containers instead of scale-to-zero.** You pay a fixed monthly Server price instead of per-vCPU-second and egress charges, with no cold starts and no CPU throttling between requests. Size the Server for peak concurrency ([How big a Server?](sizing.md)).
- **No GCP metadata server (`169.254.169.254`).** Audit code for Application Default Credentials (`@google-cloud/*`, `cloud.google.com/go/*`, Cloud Tasks, Pub/Sub, Cloud Logging): replace GCS with S3-compatible SDK calls, Cloud Tasks with a Redis/Postgres worker, and log JSON to stdout.
- **No `/cloudsql/...` Unix socket.** Point database connections at `db:5432` (or `db:3306`) over the private Compose network.

## 1. Inventory (read-only)

Inspect service structure and secret *names* without reading Secret Manager values:

```sh
gcloud run services list --region <region>
gcloud run services describe <service> --region <region> \
  --format='yaml(spec.template.spec.containers[].image,spec.template.spec.containers[].ports,spec.template.spec.containers[].resources,spec.template.spec.containers[].env[].name)'
gcloud run jobs list --region <region>
gcloud sql instances list
gcloud scheduler jobs list --location <region>
```

Check Cloud SQL engine major version and extensions (`SHOW server_version;`, `SELECT extname FROM pg_extension;`).

## 2. Write compose.yaml, yoho.yml, and .yoho/secrets

1. Cloud Run workloads already have a `Dockerfile`. Verify `wget` or `curl` is installed for healthchecks and the process listens on `0.0.0.0:${PORT:-8080}`.
2. Run `yoho init` (add `--template postgres,redis,rustfs` as needed).
3. Configure `compose.yaml`:
   - Set `PORT: "8080"` in `environment:` and `x-yoho.proxy.port: 8080` (with `response_timeout` matching your Cloud Run request timeout, `tls: true` or Cloudflare Tunnel, and no `ports:` / `container_name:`).
   - Pin Postgres/MySQL to match Cloud SQL, set `x-yoho.stateful: true` and `x-yoho.backup`, and generate a fresh password with `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or store a new alphanumeric password in 1Password/Bitwarden for composed `DATABASE_URL`).
   - Move Secret Manager entries to 1Password or Bitwarden, reference them in `.yoho/secrets`, and declare per-Service keys in `x-yoho.secrets`.
4. Configure local and off-Server [Backups](backups.md) in `yoho.yml`, then run `yoho config check` and `yoho secrets list`.

## 3. Deploy first while Cloud Run still serves

Deploy with a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}`, empty `proxy.hosts`) or a staging hostname so Cloud Run keeps serving live traffic:

```sh
yoho setup --plan
yoho plan
yoho deploy
yoho app ps
```

If moving GCS buckets to R2, B2, or `rustfs`, run an initial online `rclone sync gcs:<bucket> dst:<bucket> --checksum --progress` using `RCLONE_CONFIG_*` environment variables (never argv).

## 4. Move Cloud SQL and Cloud Storage

1. **Freeze writes**: pause Cloud Scheduler jobs, stop Pub/Sub/Task workers, and route Cloud Run traffic to a maintenance revision.
2. **Dump Cloud SQL** through `cloud-sql-proxy` (keeps Cloud SQL off public IPs; never commit `*.dump`):
   ```sh
   cloud-sql-proxy <project>:<region>:<instance> --port 15432
   # in another terminal (Postgres):
   pg_dump "postgresql://<user>:<password>@127.0.0.1:15432/<db>" \
     --format=custom --no-owner --no-privileges \
     --file=cloudsql.dump
   ```
   For MySQL, dump with `mysqldump --single-transaction --routines --triggers --set-gtid-purged=OFF -h 127.0.0.1 -P 15432 -u <user> -p <db> > cloudsql.sql`.
3. **Restore over SSH** (`yoho app exec` does not forward stdin):
   ```sh
   ssh root@YOUR_SERVER \
     'docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --exit-on-error --clean --if-exists' \
     < cloudsql.dump
   ```
4. **Final GCS sync**: rerun `rclone sync ... --checksum` and require `rclone check` to report `0 differences found`.
5. Compare row counts between Cloud SQL and the Yoho `db` Service before switching traffic.

## 5. Rehearse, cut over, and roll back

- **Rehearse first** on a second Destination with a restored copy of the dump and `proxy: {tunnel: null}` in `yoho.rehearsal.yml`.
- **Cut over**: set production `x-yoho.proxy.hosts`, run `yoho deploy`, and switch DNS from Cloud Run / GCP Load Balancer to the Server IP or Cloudflare Tunnel (or `yoho tunnel route --hostname HOST --to proxy`).
- Verify live responses, `yoho proxy logs`, `yoho app logs`, `yoho doctor`, and `yoho backup drill`.
- **Roll back**: point DNS / Tunnel back to Cloud Run / GCP Load Balancer and restore the active Cloud Run revision and Scheduler jobs. Cloud SQL still holds the pre-freeze data.
- **Clean up**: delete local dumps, rotate third-party secrets that lived in GCP Secret Manager, run `yoho schedule install`, and delete Cloud Run services, Cloud SQL instances, Memorystore, and Artifact Registry images only after several days of clean production operation.
