---
name: yoho-migrate-vercel
description: Move a Vercel app (Next.js, Nuxt, SvelteKit, Astro, Remix, or static site) to Yoho on your own Server, optionally behind Cloudflare. Use when the user wants to migrate from Vercel, cut Vercel hosting or bandwidth bills, containerize a Next.js standalone app, or replace Vercel Postgres, KV, Blob, Cron, and Preview Deployments with Yoho. Covers read-only inventory, Dockerfile and compose conversion, secrets rotation, data migration, rehearsal, DNS or Cloudflare Tunnel cutover, and rollback.
---

# Vercel to Yoho

Playbook for moving an app from Vercel to Yoho on your own Server (for example Hetzner + Cloudflare). It assumes the `yoho` skill (or `yoho --help`) for general commands; read `skills/yoho/references/config-reference.md` when editing `yoho.yml` and `x-yoho`.

Ground rules:

- Ask before changing the repo, the Server, DNS, Cloudflare, or Vercel. Inventory is read-only.
- Never print, echo, redirect, or commit secret values. Read env var *names* only; create new secret values in 1Password or Bitwarden and rotate third-party keys after cutover.
- Never delete volumes or run `docker compose down -v`. Leave the Vercel project intact (pause or disconnect git only after verification) so DNS rollback stays instant.
- Never run `docker buildx history` on a Server.

## 1. Inventory (read-only)

Inspect the repository and ask the user for what lives in the Vercel dashboard:

- Framework and runtime: check `package.json`, `next.config.*`, `nuxt.config.*`, `svelte.config.*`, `astro.config.*`, `vercel.json`.
- Vercel-specific features in use:
  - **Next.js**: `output: 'standalone'`, `next/image` optimization, ISR / `revalidate`, `middleware.ts` / `proxy.ts`, Edge runtime exports (`export const runtime = 'edge'`), `next/font`, Server Actions.
  - **`vercel.json`**: `rewrites`, `redirects`, `headers`, `crons`, `regions`, `functions` memory/duration.
  - **Storage / add-ons**: Vercel Postgres (usually Neon), Vercel KV (usually Upstash Redis), Vercel Blob, Edge Config, Marketplace integrations.
  - **Env vars**: inspect names in the Vercel dashboard or `vercel env ls` (prints names and environments, not values). Note which variables are `NEXT_PUBLIC_*` / `VITE_*` / `NUXT_PUBLIC_*` (baked at build time, non-secret) vs server-only secrets.
  - **Domains & DNS**: apex/www domains, custom domains (multi-tenant SaaS -> `x-yoho.proxy.custom_domains.allow`), whether DNS is on Cloudflare or Vercel DNS.
- Check if any code imports `@vercel/blob`, `@vercel/kv`, `@vercel/postgres`, `@vercel/edge-config`, `@vercel/analytics`, `@vercel/speed-insights`, or `@vercel/og`. Report every match before writing config.

## 2. Map Vercel concepts to Yoho

| Vercel | Yoho |
| --- | --- |
| Project / Deployment | One App (`compose.yaml` + `yoho.yml`), zero-downtime Proxy cutover for `web` |
| Production / Preview / Development envs | `destinations:` (`production`, `staging`) + `yoho preview` for PR previews |
| Serverless / Node Functions | Long-running Node or Bun container (`web` Service) behind `x-yoho.proxy` |
| Edge Network / CDN | Put Cloudflare in front (orange-cloud proxy or `proxy.tunnel`) for edge caching and DDoS protection |
| Vercel Postgres / Neon | Postgres Stateful Service (`yoho init --template postgres`) + `yoho backup`, or keep managed Postgres during phase 1 |
| Vercel KV / Upstash | Redis/Valkey Stateful Service (`yoho init --template redis`) |
| Vercel Blob | External S3-compatible store (Cloudflare R2, Backblaze B2, S3) for large/public assets, or `rustfs` (`yoho init --template rustfs`) for small buckets |
| Vercel Cron (`vercel.json` `crons`) | Dedicated worker/scheduler Service or host systemd timer (Yoho Scheduled Jobs are for Backups only) |
| Custom domains (SaaS tenants) | `x-yoho.proxy.custom_domains.allow` (on-demand Let's Encrypt TLS) |
| Preview deployments | `yoho preview up --name pr-N` from GitHub Actions |

Be explicit about differences:
- A containerized Next.js/SSR server is always on: no cold starts, no 10s/60s serverless timeout, full Node.js APIs, and `response_timeout` on `x-yoho.proxy` controls header timeout (streaming/SSE bodies are not cut off when `buffering.responses` is off, which is Yoho's default).
- In-memory caches and ISR filesystem cache (`.next/cache`) live on the container by default; mount a named volume or use a custom Redis cache handler if ISR persistence across Releases matters.
- Edge-only APIs (`export const runtime = 'edge'`) should be switched to the Node.js runtime (`nodejs`) unless there is a specific reason otherwise.

## 3. Containerize the app

For Next.js (the most common case):

1. Enable standalone output in `next.config.*`: `output: 'standalone'`.
2. Add a health route (for example `app/api/health/route.ts` returning `200 ok`) and a multi-stage `Dockerfile` (Node 22 Alpine or Bun) that:
   - Installs dependencies, copies source, passes non-secret `NEXT_PUBLIC_*` build args only (`ARG`), and runs `npm run build` / `pnpm build` / `bun run build`.
   - Copies `.next/standalone`, `.next/static`, and `public` into a minimal runtime stage.
   - Exposes `3000`, sets `HOSTNAME=0.0.0.0` and `PORT=3000`, and runs `node server.js`.
   - Includes `wget` (present in `node:22-alpine`) or `curl` for the Compose healthcheck.
3. For Nuxt (`nitro` Node preset), SvelteKit (`@sveltejs/adapter-node`), Astro (`@astrojs/node` standalone), or Vite SPA (build static files into `nginx:alpine` with SPA fallback): switch the framework adapter from the Vercel adapter to the Node or static adapter and build a matching multi-stage `Dockerfile`.
4. Add `.dockerignore` (`node_modules`, `.next`, `.git`, `.env*`, `.vercel`) so local or Server builds do not ship secrets or build artifacts.
5. Keep build-time secret tokens (e.g. private npm `NPM_TOKEN`) out of `ARG`; pass them via `builder.secrets` and `RUN --mount=type=secret,id=NPM_TOKEN`.

## 4. Write compose.yaml and yoho.yml

1. Run `yoho init` (add `--template postgres,redis,rustfs` for whichever Stateful Services replace Vercel add-ons).
2. Configure `compose.yaml`:
   - `web`: `build: .`, `restart: unless-stopped`, `healthcheck` hitting `http://127.0.0.1:3000/api/health`, `x-yoho.proxy` with `hosts`, `port: 3000`, `health_path: /api/health`, `tls: true` (omit `tls` when terminating at Cloudflare Tunnel). Never publish `ports:` or set `container_name:` on a proxied Service.
   - Non-secret env vars go in `environment:`. Never put secret values or `${SECRET}` interpolation there.
   - Secrets go in `x-yoho.secrets` with `secrets_as_env: true` if the framework reads `process.env` (note `docker inspect` can see env vars in that mode; prefer `/run/secrets/<NAME>` file reads when feasible).
   - If the app has database migrations, set `x-yoho.release_command` (must be idempotent).
   - Add `depends_on: {db: {condition: service_healthy}}` when `web` connects to `db` or `redis`.
   - If `vercel.json` defines `crons`, add a lightweight worker Service or document a host timer calling the internal endpoint (`http://web:3000/api/cron/...`) with a shared secret.
3. Configure `yoho.yml`:
   - `servers.primary.ssh`, `destinations.production`, `builder.platforms: [linux/amd64]` (match the Server architecture).
   - For Cloudflare Tunnel (`proxy.http_port: 0`, `https_port: 0`, `proxy.tunnel.token_secret: TUNNEL_TOKEN`), or direct Let's Encrypt TLS on ports 80/443 (with Cloudflare DNS-only or Full Strict).
   - Configure `backups.targets` and `backups.jobs` if any Stateful Service is added.
4. Put secret references only in `.yoho/secrets` (`KEY=$(op read op://...)` or `bw`). Use `x-yoho.generate` for a new Postgres password rather than copying Vercel Postgres's password.

## 5. Deploy and verify while Vercel still serves

1. Test with a Quick Tunnel first (`proxy: {http_port: 0, https_port: 0, tunnel: {}}` and empty `proxy.hosts`) or a staging hostname (`staging.example.com`) so Vercel keeps serving production traffic.
2. Run `yoho config check`, `yoho setup --plan` (get approval before `yoho setup`), `yoho plan`, then `yoho deploy`.
3. Verify on the preview/staging URL:
   - SSR pages, API routes, Server Actions, auth callbacks, `next/image` optimization, and static assets load with 200.
   - `yoho app ps`, `yoho app logs web -n 100`, `yoho doctor`.
   - Check memory under realistic traffic (`yoho app stats --no-stream`): Next.js standalone typically uses 150–400 MiB RAM per instance.

## 6. Migrate data (if moving Postgres, KV, or Blob)

- **Postgres (Vercel Postgres / Neon)**: follow `yoho-migrate-neon` (use the direct non-pooler URL, `pg_dump --format=custom --no-owner`, restore over SSH via `docker compose -p yoho-<app>-production exec -T db pg_restore -U postgres -d postgres --no-owner --exit-on-error --clean --if-exists < backup.dump`).
- **Vercel Blob**: list blobs via the Vercel Blob SDK/API, copy objects into Cloudflare R2 / B2 / S3 or `rustfs` (via `rclone` or a one-time script), update stored URLs or rewrite paths, and verify object counts before cutover.
- **Vercel KV (Redis)**: treat caches as cold-startable when possible; for persistent keys, export or migrate during the freeze window.

## 7. Cutover and rollback

1. Lower DNS TTL to 60s ahead of time if using direct DNS.
2. Set production `x-yoho.proxy.hosts` (and `tls: true` for direct 80/443, or named `proxy.tunnel.token_secret` for Cloudflare Tunnel). Run `yoho config check` and `yoho deploy`.
3. If migrating a database with live writes: put the Vercel app in maintenance mode (or pause writes), run the final dump/restore (and final `rclone sync` for blobs), verify row counts, then switch DNS (A/AAAA to the Server IP, or CNAME to `<tunnel-id>.cfargotunnel.com`) or update Cloudflare Tunnel routes (`yoho tunnel route --hostname HOST --to proxy`).
4. Verify live traffic: `curl -I https://example.com`, `yoho proxy logs`, `yoho app logs web -n 100`, and `yoho doctor`.
5. **Rollback**: point DNS (or Cloudflare Tunnel ingress) back to Vercel. Leave the Vercel project up for several days until you are confident.
6. **After cutover**: rotate every third-party secret that was stored in Vercel, disconnect Vercel's git auto-deploy (or delete the Vercel project once verified), and set up `yoho schedule install` + `yoho backup drill` if running Stateful Services.
