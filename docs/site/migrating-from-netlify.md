# Migrating from Netlify

Let your AI agent do it: the `yoho-migrate-netlify` skill (installed by `yoho skill install`, or [read it on GitHub](https://github.com/yoho-build/yoho/blob/main/skills/yoho-migrate-netlify/SKILL.md)) walks through converting `netlify.toml`, `_redirects`, and `_headers`, replacing Netlify Functions/Blobs/Forms, containerizing static or SSR sites, cutover, and rollback.

## What maps where

| Netlify | Yoho |
| --- | --- |
| Static site | Multi-stage `Dockerfile` ending in `nginx:alpine` or `caddy:alpine` behind `x-yoho.proxy` |
| SSR site (Next.js, Astro, Nuxt, SvelteKit) | Node or Bun container using the framework's standalone/Node adapter behind `x-yoho.proxy` |
| Global Edge CDN | Cloudflare in front (orange-cloud proxy or [Cloudflare Tunnel](cloudflare-tunnel.md)) for asset caching and DDoS protection |
| `_redirects` & `_headers` | `nginx.conf` / `Caddyfile` rules (static) or framework middleware/config (SSR) |
| Netlify Functions / Edge Functions | Framework API routes or a dedicated backend Service routed via `x-yoho.proxy.path_prefixes` |
| Scheduled Functions | Dedicated worker/scheduler Service or host systemd timer (Yoho Scheduled Jobs are for Backups only) |
| Netlify Blobs | Cloudflare R2, Backblaze B2, S3, or `rustfs` ([Object storage](object-storage.md)) |
| Netlify Forms | A `POST` handler in your app (export existing submissions from Netlify first) |
| Deploy Previews | [Preview environments](previews.md) (`yoho preview up --name pr-N`) |
| Environment variables | Build args / `environment:` for public config; 1Password/Bitwarden -> `.yoho/secrets` + `x-yoho.secrets` for secrets |

### What changes operationally

- **Netlify DNS.** If your domain's nameservers point to Netlify DNS, transfer DNS to Cloudflare or your registrar *before* or *separately from* the HTTP cutover so email (`MX`, `TXT`/`SPF`/`DKIM`) records keep working uninterrupted.
- **Netlify Image CDN (`/.netlify/images`).** Switch to your framework's image component (such as `next/image` with `sharp` or Astro assets), Cloudflare Image Resizing, or an `imgproxy` Compose Service.

## 1. Inventory

Check `netlify.toml`, `public/_redirects`, `public/_headers`, `netlify/functions/`, and `netlify/edge-functions/`:

- Identify whether the site is pure static or SSR, and flag every use of `@netlify/blobs`, `@netlify/functions`, `data-netlify="true"`, or `/.netlify/images`.
- Export historical **Netlify Forms** submissions as CSV/JSON before leaving.
- Read environment variable *names* from the Netlify dashboard (do not run `netlify env:list --plain` into files or logs, as `--plain` prints secret values).

## 2. Containerize static or SSR sites

### Static sites

Build into `nginx:alpine` (or `caddy:alpine`) with a `/up` health endpoint and your `_redirects` / `_headers` rules:

```dockerfile
FROM node:22-alpine AS builder
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci
COPY . .
RUN npm run build

FROM nginx:alpine
COPY nginx.conf /etc/nginx/conf.d/default.conf
COPY --from=builder /app/dist /usr/share/nginx/html
EXPOSE 8080
```

Translate SPA catch-all rules (`/* /index.html 200`) to `try_files $uri $uri/ /index.html;`, set long `Cache-Control: public, max-age=31536000, immutable` on hashed assets, and `no-cache` on `index.html`.

### SSR sites and Functions

1. Swap the Netlify adapter for the Node/standalone adapter (`output: 'standalone'` for Next.js, `@astrojs/node` standalone for Astro, `@sveltejs/adapter-node` for SvelteKit, default `node-server` Nitro preset for Nuxt).
2. Move `netlify/functions/*` into framework API routes or a sibling backend Service. Add a rewrite if existing clients still hit `/.netlify/functions/<name>`.
3. Replace `@netlify/blobs` with S3 SDK calls against Cloudflare R2, B2, S3, or `http://rustfs:9000` and copy existing blob objects before cutover.
4. Replace `data-netlify="true"` forms with a `POST` route plus bot protection (such as Turnstile or a honeypot).

## 3. Write compose.yaml, yoho.yml, and .yoho/secrets

Run `yoho init` (add `--template postgres,rustfs` if needed), set `x-yoho.proxy` (`hosts`, `port`, `health_path`, `tls: true` or Cloudflare Tunnel) and a Compose `healthcheck` on `web`, put secret references in `.yoho/secrets` (never values), and validate:

```sh
yoho config check
yoho secrets list
```

## 4. Deploy first while Netlify still serves

Test with a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}`, empty `proxy.hosts`) or a staging hostname so Netlify keeps serving production traffic:

```sh
yoho setup --plan
yoho plan
yoho deploy
yoho app ps
```

Verify redirects and headers with `curl -I`, test migrated API/function paths and form submissions, and run `yoho doctor`.

## 5. Cut over, roll back, and clean up

- **Cut over**: set production `x-yoho.proxy.hosts`, run `yoho deploy`, and switch DNS records to the Server IP or Cloudflare Tunnel (or `yoho tunnel route --hostname HOST --to proxy`).
- **Roll back**: point DNS / Tunnel ingress back to Netlify; the Netlify site remains intact.
- **Clean up**: rotate third-party API secrets that lived in Netlify, disable Netlify auto-publishing (or delete the site after several days of verified traffic), and run `yoho schedule install` if you added Stateful Services.
