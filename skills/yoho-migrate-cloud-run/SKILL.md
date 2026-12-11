---
name: yoho-migrate-cloud-run
description: Move a Google Cloud Run service or stack (Cloud Run services and jobs, Cloud SQL Postgres/MySQL, Memorystore Redis, Secret Manager, Cloud Storage GCS, and Cloud Scheduler) to Yoho on your own Server. Use when the user wants to migrate from Google Cloud Run, replace GCP managed services with Docker Compose and Yoho, dump Cloud SQL over cloud-sql-proxy, or move off GCP hosting and egress bills.
---

# Google Cloud Run to Yoho

Playbook for moving containerized workloads from Google Cloud Run (and companion GCP services) to Yoho on your own Server. It assumes the `yoho` skill (or `yoho --help`) for general commands; read `skills/yoho/references/config-reference.md` when editing `yoho.yml` and `x-yoho`.

Ground rules:

- Ask before changing the repo, the Server, DNS, Cloudflare, or GCP. Inventory is read-only.
- Never print, echo, redirect, or commit secret values. Do not run `gcloud secrets versions access` into files or chat. Inspect secret *names* and env var *names* only; create fresh values in 1Password or Bitwarden and rotate third-party keys after cutover.
- Never delete volumes or run `docker compose down -v`. Keep Cloud Run and Cloud SQL intact until Yoho is verified for several days.
- Never run `docker buildx history` on a Server.

## 1. Inventory (read-only)

Inspect the Cloud Run service configuration (names and structure; check that no inline plaintext secret values exist in `env:` before displaying or saving):

```sh
gcloud run services list --region <region>
gcloud run services describe <service> --region <region> --format='yaml(spec.template.spec.containers[].image,spec.template.spec.containers[].ports,spec.template.spec.containers[].resources,spec.template.spec.containers[].env[].name,spec.template.metadata.annotations)'
gcloud run jobs list --region <region>
gcloud sql instances list
gcloud scheduler jobs list --location <region>
```

Record:

- Container images, Dockerfiles, ports (Cloud Run defaults to `PORT=8080`), CPU/memory limits, startup/liveness probes, and request timeout.
- Env var *names* and which ones come from **Secret Manager** (`valueFrom.secretKeyRef` or volume mounts under `/secrets/...`).
- Cloud SQL instances (engine, version, database names, private IP vs Unix socket `/cloudsql/<project>:<region>:<instance>`).
- Memorystore (Redis/Valkey) instances and VPC connectors.
- Cloud Storage (GCS) buckets and whether the app uses the GCS client SDK or the S3-compatible XML/HMAC API.
- Cloud Run Jobs (migrations, batch tasks) and Cloud Scheduler / Cloud Tasks / Pub/Sub triggers.
- Custom domain mappings or External HTTPS Load Balancer / Cloud Armor in front of Cloud Run.
- GCP IAM / Application Default Credentials (ADC) calls inside the app (`@google-cloud/*`, `cloud.google.com/go/*`, metadata server `169.254.169.254`). Flag every one: they will not work on a non-GCP Server without explicit credentials or replacement.

## 2. Map Google Cloud Run concepts to Yoho

| Google Cloud Run / GCP | Yoho |
| --- | --- |
| Cloud Run Service | Proxied Compose Service (`x-yoho.proxy`: `hosts`, `port`, `health_path`, `response_timeout`, `tls: true`) |
| Cloud Run Job (migrations) | `x-yoho.release_command` (runs before Proxy cutover) |
| Cloud Run Job (batch / scheduled) + Cloud Scheduler | Dedicated worker/scheduler Service or host systemd timer (Yoho Scheduled Jobs are for Backups only) |
| Artifact Registry | Optional — drop the registry and build/ship over SSH, or configure `registry:` in `yoho.yml` |
| Secret Manager (env or mounted volume) | `.yoho/secrets` (1Password/Bitwarden refs) + `x-yoho.secrets` (files at `/run/secrets/<NAME>` by default, or `secrets_as_env: true`) |
| Cloud SQL (Postgres / MySQL) | Stateful Service (`yoho init --template postgres`, `x-yoho.stateful: true`, `x-yoho.backup.dump`) |
| Memorystore (Redis) | Redis/Valkey Stateful Service (`yoho init --template redis`) |
| Cloud Storage (GCS) | Cloudflare R2, Backblaze B2, S3, or `rustfs` (`yoho init --template rustfs`), synced with `rclone sync` |
| Cloud Armor / External HTTPS LB | Cloudflare proxy / Cloudflare Tunnel + kamal-proxy |

Be explicit about differences:
- Cloud Run scales to zero and bursts per-request containers; Yoho runs always-on containers on your Server at fixed cost (no cold starts, predictable billing, background threads work normally without CPU throttling between requests). Size the Server for peak concurrency (`docs/site/sizing.md`).
- Replace `/cloudsql/<instance>` Unix socket connections with standard TCP to `db:5432` (Postgres) or `db:3306` (MySQL) on the Compose network.
- Match Cloud Run's request timeout with `x-yoho.proxy.response_timeout` (seconds to response headers; streaming/SSE bodies are not cut off when `buffering.responses` is off).

## 3. Write compose.yaml, yoho.yml, and .yoho/secrets

1. Cloud Run workloads already have a `Dockerfile` (or container image). Ensure the runtime image has `wget` or `curl` for the Compose healthcheck and listens on `0.0.0.0:${PORT:-8080}`.
2. Run `yoho init` (add `--template postgres,redis,rustfs` as needed).
3. Configure `compose.yaml`:
   - Proxied Services: `build: .`, `environment: {PORT: "8080"}`, `restart: unless-stopped`, `healthcheck`, `x-yoho.proxy` (`hosts`, `port: 8080`, `health_path`, `response_timeout`, `tls: true` unless behind Cloudflare Tunnel), no `ports:` or `container_name:`.
   - Databases: pin major version to match Cloud SQL (`SHOW server_version;`), `x-yoho.stateful: true`, `x-yoho.generate: {POSTGRES_PASSWORD: password32}` (or password manager ref for composed `DATABASE_URL`), `x-yoho.backup`.
   - Secrets: move Secret Manager keys to 1Password/Bitwarden, reference them in `.yoho/secrets`, declare per Service in `x-yoho.secrets`. If the app mounted Secret Manager files at a fixed path, update it to `/run/secrets/<NAME>` (`<NAME>_FILE`) or set `secrets_as_env: true`.
4. Replace any remaining GCP ADC dependencies (e.g. GCS -> S3 SDK, Cloud Logging -> stdout JSON logs, Cloud Tasks -> Redis/Postgres queue worker).
5. Configure `backups.targets` (local + off-Server) and `backups.jobs` in `yoho.yml`.
6. Run `yoho config check` and `yoho secrets list`.

## 4. First deploy while Cloud Run still serves

1. Deploy initially with a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}` and empty `proxy.hosts`) or a staging hostname so Cloud Run keeps serving live traffic.
2. Run `yoho setup --plan` (get user approval before `yoho setup`), `yoho plan`, `yoho deploy`, `yoho app ps`.
3. If migrating GCS buckets to R2/B2/`rustfs`, run an initial online `rclone sync gcs:<bucket> dst:<bucket> --checksum --progress` using `RCLONE_CONFIG_*` env vars (never argv).

## 5. Migrate Cloud SQL and Cloud Storage

1. **Freeze writes**: pause Cloud Scheduler jobs, stop Pub/Sub/Task consumers, and set the Cloud Run service to maintenance mode (or route traffic to a static maintenance revision).
2. **Dump Cloud SQL** via `cloud-sql-proxy` (no public IP exposure needed; never commit `*.dump`):
   ```sh
   cloud-sql-proxy <project>:<region>:<instance> --port 15432
   ```
   In another terminal (Postgres):
   ```sh
   pg_dump "postgresql://<user>:<password>@127.0.0.1:15432/<db>" \
     --format=custom --no-owner --no-privileges \
     --file=cloudsql.dump
   ```
   (For MySQL, use `mysqldump --single-transaction --routines --triggers --set-gtid-purged=OFF -h 127.0.0.1 -P 15432 -u <user> -p <db> > cloudsql.sql`.)
3. **Restore over SSH** (`yoho app exec` does not forward stdin):
   ```sh
   ssh root@YOUR_SERVER \
     'docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --exit-on-error --clean --if-exists' \
     < cloudsql.dump
   ```
4. **Final GCS sync**: re-run `rclone sync ... --checksum` and require `rclone check` to report `0 differences found`.
5. **Verify counts**: compare table row counts between Cloud SQL and the Yoho `db` Service before switching traffic.

## 6. Cutover, rollback, and cleanup

1. Rehearse on a second Destination first when the App matters (`proxy: {tunnel: null}` in `yoho.rehearsal.yml`, restored copy of data, test-mode API keys).
2. Set production `x-yoho.proxy.hosts`, run `yoho config check` and `yoho deploy`.
3. Switch DNS from Cloud Run / GCP Load Balancer to the Server IP (A/AAAA) or Cloudflare Tunnel CNAME (or `yoho tunnel route --hostname HOST --to proxy`).
4. Verify public health URLs, `yoho proxy logs`, `yoho app logs`, `yoho doctor`, and `yoho backup run` + `yoho backup drill`.
5. **Rollback**: point DNS / Tunnel ingress back to Cloud Run / GCP Load Balancer and restore the normal Cloud Run revision and Scheduler jobs. Cloud SQL still holds the pre-freeze data.
6. **Cleanup**: delete local dumps, rotate third-party secrets that lived in GCP Secret Manager, run `yoho schedule install`, and delete Cloud Run services, Cloud SQL instances, Memorystore, and Artifact Registry images only after several days of verified production traffic.
