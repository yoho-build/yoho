# Migrating from Vercel

Let your AI agent do it: the `yoho-migrate-vercel` skill (installed by `yoho skill install`, or [read it on GitHub](https://github.com/yoho-build/yoho/blob/main/skills/yoho-migrate-vercel/SKILL.md)) walks through inventory, containerization, secrets rotation, data migration, rehearsal, cutover, and rollback.

Yoho runs your Next.js, Nuxt, SvelteKit, Astro, or static site as a container on your own Server (for example Hetzner) behind kamal-proxy, with zero-downtime deploys and optional Cloudflare CDN or [Cloudflare Tunnel](cloudflare-tunnel.md) in front. Fixed Server cost replaces per-seat, bandwidth, function-invocation, and image-optimization billing.

## What maps where

| Vercel | Yoho |
| --- | --- |
| Project / Production deployment | One App (`compose.yaml` + `yoho.yml`) with zero-downtime Proxy cutovers |
| Serverless / Node Functions | Always-on Node or Bun container (`web` Service) behind `x-yoho.proxy` |
| Edge Network / CDN | Cloudflare in front (orange-cloud proxy or `proxy.tunnel`) for edge caching and DDoS protection |
| Preview deployments | [Preview environments](previews.md) (`yoho preview up --name pr-N` in GitHub Actions) |
| Custom domains (multi-tenant SaaS) | [Customer-owned domains](custom-domains.md) (`x-yoho.proxy.custom_domains.allow`, on-demand TLS) |
| Vercel Postgres / Neon | Postgres Stateful Service (`yoho init --template postgres`) + [Backups](backups.md); see [Migrating from Neon](migrating-from-neon.md) |
| Vercel KV / Upstash | Redis/Valkey Stateful Service (`yoho init --template redis`) |
| Vercel Blob | Cloudflare R2, Backblaze B2, or S3 for large/public assets, or `rustfs` (`yoho init --template rustfs`); see [Object storage](object-storage.md) |
| Vercel Cron (`vercel.json`) | Dedicated worker/scheduler Service or host systemd timer (Yoho Scheduled Jobs are for Backups only) |
| Environment variables | Public build args / Compose `environment:`; secrets in 1Password or Bitwarden -> `.yoho/secrets` + `x-yoho.secrets` |

### What changes operationally

- **Always-on server, no cold starts.** Streaming responses (SSE, AI chat responses) are not cut off after headers are sent as long as `x-yoho.proxy.buffering.responses` stays off (Yoho's default). Raise `response_timeout` if a route takes more than 30 seconds before sending headers.
- **No Edge runtime.** Switch `export const runtime = 'edge'` routes to `'nodejs'` unless you keep a separate edge worker.
- **ISR cache.** Next.js stores ISR artifacts in `.next/cache` inside the container. Mount a named volume or use a Redis cache handler if cached pages must survive across Releases.

## 1. Inventory

Check the repository and the Vercel dashboard before editing anything:

- Inspect `package.json`, `next.config.*` / `nuxt.config.*` / `svelte.config.*` / `astro.config.*`, and `vercel.json` (`rewrites`, `redirects`, `headers`, `crons`).
- Search for Vercel SDK imports (`@vercel/blob`, `@vercel/kv`, `@vercel/postgres`, `@vercel/edge-config`, `@vercel/analytics`, `@vercel/speed-insights`) so every dependency has a replacement plan.
- List environment variable *names* with `vercel env ls` (do not export values to files or commit them). Separate build-time public variables (`NEXT_PUBLIC_*`, `VITE_*`) from server secrets.

## 2. Containerize the app

For Next.js, enable standalone output in `next.config.*`:

```js
export default {
  output: 'standalone',
}
```

Add a lightweight health endpoint (for example `app/api/health/route.ts` returning `200 ok`) and a multi-stage `Dockerfile`:

```dockerfile
FROM node:22-alpine AS builder
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci
COPY . .
ARG NEXT_PUBLIC_SITE_URL
ENV NEXT_PUBLIC_SITE_URL=$NEXT_PUBLIC_SITE_URL
RUN npm run build

FROM node:22-alpine AS runner
WORKDIR /app
ENV NODE_ENV=production HOSTNAME=0.0.0.0 PORT=3000
COPY --from=builder /app/public ./public
COPY --from=builder /app/.next/standalone ./
COPY --from=builder /app/.next/static ./.next/static
EXPOSE 3000
CMD ["node", "server.js"]
```

Add `.dockerignore` excluding `node_modules`, `.next`, `.git`, `.vercel`, and `.env*`. Keep private build tokens (such as `NPM_TOKEN`) out of `ARG`; pass them with `builder.secrets` and `RUN --mount=type=secret,id=NPM_TOKEN`.

For other frameworks, swap the Vercel adapter for the Node or static adapter:

- **Nuxt**: default `node-server` Nitro preset.
- **SvelteKit**: `@sveltejs/adapter-node`.
- **Astro**: `@astrojs/node` in `standalone` mode (or `nginx:alpine` for static output).
- **Vite / React SPA**: build static files into `nginx:alpine` with `try_files $uri $uri/ /index.html;`.

## 3. Write compose.yaml, yoho.yml, and secrets

Run `yoho init` (add `--template postgres,redis,rustfs` for any Stateful Services replacing Vercel add-ons):

```yaml
# compose.yaml
services:
  web:
    build: .
    restart: unless-stopped
    environment:
      NODE_ENV: production
      PORT: "3000"
    healthcheck:
      test: ["CMD", "wget", "-qO-", "http://127.0.0.1:3000/api/health"]
      interval: 5s
      timeout: 3s
      retries: 3
    x-yoho:
      proxy:
        hosts: [app.example.com]
        port: 3000
        health_path: /api/health
        tls: true                    # omit when terminating at Cloudflare Tunnel
      secrets: [AUTH_SECRET, DATABASE_URL]
      secrets_as_env: true           # Next.js reads process.env
```

::: warning
Never paste secret values into `compose.yaml`, `yoho.yml`, or `.yoho/secrets`. Store references in `.yoho/secrets` (`AUTH_SECRET=$(op read op://Production/myapp/AUTH_SECRET)`), and plan to rotate every third-party secret that lived in Vercel once traffic moves. See [Secrets](secrets.md).
:::

## 4. Deploy first while Vercel still serves

Test on a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}` with empty `x-yoho.proxy.hosts`) or a staging hostname so production traffic stays on Vercel:

```sh
yoho config check
yoho setup --plan
yoho plan
yoho deploy
yoho app ps
```

Check SSR routes, API handlers, Server Actions, auth callbacks, image optimization, and memory usage (`yoho app stats --no-stream`).

## 5. Migrate data and switch traffic

- **Postgres**: follow [Migrating from Neon](migrating-from-neon.md) or [Migrating from Supabase](migrating-from-supabase.md) if your database is moving too.
- **Blobs**: copy objects to Cloudflare R2, Backblaze B2, S3, or `rustfs` with `rclone sync --checksum` and verify with `rclone check` ([Object storage](object-storage.md#moving-data-in)).
- **DNS or Cloudflare Tunnel**: lower DNS TTL to 60s beforehand. Set your production `hosts` (and `tls: true` for ports 80/443, or configure a named [Cloudflare Tunnel](cloudflare-tunnel.md)), run `yoho deploy`, then switch DNS (A/AAAA to the Server IP, or CNAME to the tunnel) or run `yoho tunnel route --hostname app.example.com --to proxy`.
- Verify live responses, `yoho proxy logs`, `yoho app logs web -n 100`, and `yoho doctor`.

## 6. Roll back and clean up

- **Roll back**: point DNS or Cloudflare Tunnel ingress back to Vercel. Leave the Vercel project untouched during the first few days so rollback is a single DNS or route change.
- **Clean up**: rotate third-party API secrets that were stored in Vercel, disconnect Vercel's git auto-deploy (or delete the project once verified), and install scheduled Backups (`yoho schedule install`) if you added Stateful Services.
