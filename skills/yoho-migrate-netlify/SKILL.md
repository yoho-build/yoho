---
name: yoho-migrate-netlify
description: Move a Netlify site or full-stack app (netlify.toml, static sites, Astro/Next.js/Nuxt/SvelteKit SSR, Netlify Functions, Blobs, Forms, and _redirects/_headers) to Yoho on your own Server, optionally behind Cloudflare. Use when the user wants to migrate from Netlify, cut Netlify bandwidth or function bills, replace Netlify Functions/Blobs/Forms, or self-host a static or SSR site with Yoho.
---

# Netlify to Yoho

Playbook for moving a site or SSR app from Netlify to Yoho on your own Server (often paired with Cloudflare for CDN caching). It assumes the `yoho` skill (or `yoho --help`) for general commands; read `skills/yoho/references/config-reference.md` when editing `yoho.yml` and `x-yoho`.

Ground rules:

- Ask before changing the repo, the Server, DNS, Cloudflare, or Netlify. Inventory is read-only.
- Never print, echo, redirect, or commit secret values. Inspect env var *names* only (`netlify env:list --plain` prints values — do not use `--plain`; read names from the Netlify dashboard or `netlify env:list` without values).
- Never delete volumes or run `docker compose down -v`. Keep the Netlify site intact until Yoho is verified for several days.
- Never run `docker buildx history` on a Server.

## 1. Inventory (read-only)

Inspect the repository (`netlify.toml`, `public/_redirects`, `public/_headers`, `netlify/functions/`, `netlify/edge-functions/`, `package.json`) and ask the user about dashboard-only settings:

- Site type:
  - **Pure static site** (Hugo, Eleventy, Vite/React SPA, static Astro/Next export).
  - **SSR framework** (Next.js, Astro, Nuxt, SvelteKit, Remix) using a Netlify adapter.
- Netlify-only platform features in use (report every match before editing):
  - **Netlify Functions / Background Functions / Scheduled Functions** (`netlify/functions/`, `@netlify/functions`).
  - **Netlify Edge Functions** (`netlify/edge-functions/`, Deno runtime).
  - **Netlify Blobs** (`@netlify/blobs`).
  - **Netlify Forms** (`data-netlify="true"` or `netlify` HTML form attributes — export existing submissions from the Netlify dashboard before leaving!).
  - **Netlify Image CDN** (`/.netlify/images?...`).
  - **Netlify Identity** (deprecated) or Split Testing / Branch Subdomains.
  - **`_redirects` / `_headers` / `[[redirects]]` / `[[headers]]`** (especially 200 reverse-proxy rules, SPA catch-all `/* /index.html 200`, and 301/302 redirects).
- Environment variable *names* only (distinguish build-time public vars like `VITE_*`/`PUBLIC_*` from server secrets).
- Custom domains and whether DNS is hosted on Netlify DNS or an external registrar/Cloudflare.

## 2. Map Netlify concepts to Yoho

| Netlify | Yoho |
| --- | --- |
| Static site | Multi-stage `Dockerfile` building assets into `nginx:alpine` or `caddy:alpine` behind `x-yoho.proxy` |
| SSR site (Next/Astro/Nuxt/SvelteKit) | Node/Bun container using the framework's standalone/Node adapter behind `x-yoho.proxy` |
| Global Edge CDN | Put Cloudflare in front (proxy or `proxy.tunnel`) for static asset caching and DDoS protection |
| `_redirects` & `_headers` | `nginx.conf` / `Caddyfile` rules (static sites) or framework config/middleware (SSR sites) |
| Netlify Functions / Edge Functions | Framework API routes (SSR) or a dedicated backend Service (Node/Go/Python) routed via `x-yoho.proxy.path_prefixes` |
| Scheduled Functions | Worker/scheduler Service or host systemd timer (Yoho Scheduled Jobs are for Backups only) |
| Netlify Blobs | External S3-compatible store (Cloudflare R2, B2, S3) or `rustfs` (`yoho init --template rustfs`) |
| Netlify Forms | Small POST handler in your app (or dedicated form Service storing in Postgres/sending email) |
| Deploy Previews | `yoho preview up --name pr-N` from GitHub Actions |
| Env vars | Non-secret build args / `environment:`; secrets in 1Password/Bitwarden -> `.yoho/secrets` + `x-yoho.secrets` |

Be explicit about differences:
- `/.netlify/images` has no drop-in Yoho built-in: switch to the framework's image component (e.g. `next/image` with `sharp`, Astro assets, or Cloudflare Image Resizing / an `imgproxy` Compose Service).
- If DNS currently runs on **Netlify DNS**, plan a DNS registrar nameserver transfer (e.g. to Cloudflare DNS) *before* or *separately from* the HTTP cutover so email (`MX`, `TXT`/`SPF`/`DKIM`) records are never disrupted.

## 3. Containerize and replace Netlify adapters

### Static sites

1. Build stage: run the build command from `netlify.toml` (`npm run build`, `hugo`, etc.) with only non-secret public build args.
2. Runtime stage: `nginx:alpine` (or `caddy:alpine`) serving the `publish` directory on port 8080 (non-root) with:
   - A `/up` or `/healthz` endpoint returning `200 ok`.
   - Every rule translated from `_redirects` / `[[redirects]]` (301/302 redirects, SPA `try_files $uri $uri/ /index.html;`, and proxy rules).
   - Security and cache headers translated from `_headers` / `[[headers]]` (`Cache-Control: public, max-age=31536000, immutable` on hashed assets, `no-cache` on `index.html`).

### SSR sites and Functions

1. Swap the Netlify framework adapter for the Node/standalone adapter:
   - Next.js: `output: 'standalone'` in `next.config.*`, remove `@netlify/plugin-nextjs`.
   - Astro: `@astrojs/node` (`mode: 'standalone'`).
   - SvelteKit: `@sveltejs/adapter-node`.
   - Nuxt: default `node-server` Nitro preset.
2. Move `netlify/functions/*` handlers into the framework's API routes or a dedicated Express/Hono/Fastify Service; keep the exact URL paths (or add rewrites/redirects so `/.netlify/functions/<name>` keeps working for existing clients if needed).
3. Replace `@netlify/blobs` with S3 SDK calls pointing to R2/B2/S3 or `http://rustfs:9000` (path-style), and copy existing blob objects before cutover.
4. Replace `data-netlify="true"` forms with a real `POST` endpoint (with spam protection like Turnstile/honeypot) and export historical Netlify Form submissions to CSV/JSON first.
5. Add `.dockerignore` (`.git`, `node_modules`, `.netlify`, `.env*`, `dist`, `.next`).

## 4. Write compose.yaml, yoho.yml, and .yoho/secrets

1. Run `yoho init` (plus `--template postgres,rustfs` if adding persistence or local S3).
2. Configure `web` in `compose.yaml`:
   - `build: .`, `restart: unless-stopped`, `healthcheck` (`wget -qO- http://127.0.0.1:<port>/up`), `x-yoho.proxy` with `hosts`, `port`, `health_path`, `tls: true` (omit `tls` behind Cloudflare Tunnel). No `ports:` or `container_name:`.
   - Keep `builder.secrets` + `RUN --mount=type=secret` for private build-time tokens.
   - Declare runtime secrets in `x-yoho.secrets` (`secrets_as_env: true` if read via `process.env`) with references in `.yoho/secrets`.
3. Run `yoho config check` and `yoho secrets list`.

## 5. First deploy and verify while Netlify still serves

1. Deploy first with a Quick Tunnel (`proxy: {http_port: 0, https_port: 0, tunnel: {}}` and empty `proxy.hosts`) or a staging hostname so Netlify keeps serving production traffic.
2. Run `yoho setup --plan` (get user approval before `yoho setup`), `yoho plan`, `yoho deploy`, `yoho app ps`.
3. Verify on the preview URL:
   - Redirects and response headers (`curl -I`) match `_redirects` / `_headers`.
   - All migrated API/function routes, forms, and SSR pages return expected status codes.
   - `yoho doctor` and `yoho app logs web -n 100`.

## 6. Cutover, rollback, and cleanup

1. If migrating DNS off Netlify DNS, move nameservers first while still pointing A/CNAME records at Netlify, and wait for propagation with zero HTTP change.
2. Set production `x-yoho.proxy.hosts` (with `tls: true` for direct 80/443, or named Cloudflare Tunnel), run `yoho config check` and `yoho deploy`.
3. Switch DNS records to the Server IP (A/AAAA) or Cloudflare Tunnel CNAME (or `yoho tunnel route --hostname HOST --to proxy`).
4. Verify live URLs, redirects, cache headers, form submissions, `yoho proxy logs`, and `yoho doctor`.
5. **Rollback**: switch DNS / Tunnel ingress back to Netlify; the Netlify site remains intact.
6. **Cleanup**: rotate third-party secrets that lived in Netlify, disable Netlify auto-publishing/builds (or delete the site after several days of clean traffic), and set up `yoho schedule install` if running Stateful Services.
