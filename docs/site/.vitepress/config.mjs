import { defineConfig } from 'vitepress'
import { relative } from 'node:path'
import { siteDir, rewrites, sourceLink, headingSlug } from './routes.mjs'

const site = 'https://yohobuild.com'

const guide = [
  ['Getting started', 'getting-started'],
  ['5-minute quickstart', 'quickstart'],
  ['Set up with your AI agent', 'agents'],
  ['Configuration', 'configuration'],
  ['Preview environments', 'previews'],
  ['Secrets', 'secrets'],
  ['What is in the deploy path', 'deploy-path'],
  ['Zero-downtime & proxy', 'zero-downtime'],
  ['Customer-owned domains', 'custom-domains'],
  ['Cloudflare Tunnel', 'cloudflare-tunnel'],
  ['Builds & image transport', 'builds'],
  ['Backups & restore', 'backups'],
  ['Scheduled jobs', 'scheduled-jobs'],
  ['Object storage', 'object-storage'],
  ['Server setup', 'setup'],
  ['How big a Server?', 'sizing'],
  ['Roles', 'roles'],
  ['Swarm', 'swarm'],
  ['WireGuard mesh', 'mesh'],
  ['High availability & recovery', 'high-availability'],
  ['Postgres primary & standby', 'postgres-replication'],
  ['MariaDB primary & replica', 'mysql-replication'],
  ['Support matrix', 'support-matrix'],
  ['Compare', 'compare'],
  ['Dashboards (tui / ui)', 'dashboards'],
  ['Sharing one App with a team', 'team-access'],
  ['Team access over Tailscale', 'access-tailscale'],
  ['Hooks & env vars', 'hooks'],
  ['CLI reference', 'cli']
].map(([text, slug]) => ({ text, link: `/${slug}/` }))

export default defineConfig({
  title: 'Yoho',
  description: 'Deploy Docker Compose apps to your own servers over SSH.',
  lang: 'en-US',
  // Rewrites emit directories, not extensionless .html aliases or SPA fallbacks.
  cleanUrls: true,
  rewrites,
  // public/skill.md is served as a file, not rendered as a page.
  srcExclude: ['public/**'],
  ignoreDeadLinks: false,
  head: [
    ['link', { rel: 'icon', type: 'image/svg+xml', href: '/assets/logo.svg' }],
    // Social card: docs/site/assets/og.svg, rendered to public/og.png and public/twitter.png by `npm run docs:og`.
    ['meta', { property: 'og:type', content: 'website' }],
    ['meta', { property: 'og:site_name', content: 'Yoho' }],
    ['meta', { property: 'og:image', content: `${site}/og.png` }],
    ['meta', { property: 'og:image:width', content: '1200' }],
    ['meta', { property: 'og:image:height', content: '630' }],
    ['meta', { property: 'og:image:alt', content: 'Yoho: deploy Docker Compose apps to your own servers. compose.yaml to SSH to your Server.' }],
    ['meta', { name: 'twitter:card', content: 'summary_large_image' }],
    ['meta', { name: 'twitter:image', content: `${site}/twitter.png` }],
    ['meta', { name: 'twitter:image:alt', content: 'Yoho: deploy Docker Compose apps to your own servers. compose.yaml to SSH to your Server.' }]
  ],
  markdown: {
    anchor: { slugify: headingSlug },
    headers: { slugify: headingSlug },
    config(md) {
      // Keep repo-friendly .md links in source; resolve them before VP validates links.
      md.core.ruler.push('yoho-source-links', state => {
        // Inline title parsing (frontmatter title) has no file: nothing to resolve.
        const file = state.env?.realPath || state.env?.path
        if (!file) return
        const source = relative(siteDir, file).replaceAll('\\', '/')
        for (const block of state.tokens) {
          for (const token of block.children || []) {
            if (token.type === 'link_open') {
              token.attrSet('href', sourceLink(token.attrGet('href'), source))
            }
          }
        }
      })
    }
  },
  transformPageData(page) {
    const url = `${site}/` + page.relativePath.replace(/index\.md$/, '').replace(/\.md$/, '.html')
    const title = page.relativePath === 'index.md' ? 'Yoho: deploy Docker Compose apps to your own servers' : `${page.title} | Yoho`
    const description = page.description || page.frontmatter.hero?.tagline || 'Deploy Docker Compose apps to your own servers over SSH.'
    page.frontmatter.head ??= []
    page.frontmatter.head.push(
      ['link', { rel: 'canonical', href: url }],
      ['meta', { property: 'og:url', content: url }],
      ['meta', { property: 'og:title', content: title }],
      ['meta', { property: 'og:description', content: description }],
      ['meta', { name: 'twitter:title', content: title }],
      ['meta', { name: 'twitter:description', content: description }]
    )
  },
  themeConfig: {
    logo: { src: '/assets/logo.svg', alt: 'Yoho' },
    nav: [
      { text: 'Guide', link: '/getting-started/' },
      { text: 'Compare', link: '/compare/' },
      { text: 'CLI reference', link: '/cli/' },
      { text: 'GitHub', link: 'https://github.com/yoho-build/yoho' }
    ],
    sidebar: [
      { text: 'Home', link: '/' },
      { text: 'Documentation', items: guide },
      { text: 'Migrating', items: [
        { text: 'From Vercel', link: '/migrating-from-vercel/' },
        { text: 'From Supabase', link: '/migrating-from-supabase/' },
        { text: 'From Railway', link: '/migrating-from-railway/' },
        { text: 'From Render', link: '/migrating-from-render/' },
        { text: 'From Fly.io', link: '/migrating-from-fly/' },
        { text: 'From Heroku', link: '/migrating-from-heroku/' },
        { text: 'From Netlify', link: '/migrating-from-netlify/' },
        { text: 'From DigitalOcean App Platform', link: '/migrating-from-digitalocean/' },
        { text: 'From Google Cloud Run', link: '/migrating-from-cloud-run/' },
        { text: 'From Neon', link: '/migrating-from-neon/' },
        { text: 'From Kamal', link: '/migrating-from-kamal/' },
        { text: 'From Coolify', link: '/migrating-from-coolify/' },
        { text: 'From Dokploy', link: '/migrating-from-dokploy/' }
      ] },
      { text: 'FAQ', link: '/faq/' },
      { text: 'Contributing', link: '/contributing/' }
    ],
    search: { provider: 'local' },
    outline: [2, 3],
    editLink: {
      pattern: 'https://github.com/yoho-build/yoho/edit/main/docs/site/:path',
      text: 'Edit this page on GitHub'
    },
    footer: {
      message: 'Released under the <a href="https://github.com/yoho-build/yoho/blob/main/LICENSE">MIT License</a>.',
      copyright: '<a href="https://github.com/yoho-build/yoho">Yoho · open source, Compose-native</a>'
    }
  },
  vite: {
    server: { host: '127.0.0.1' },
    plugins: [{
      name: 'yoho-disable-open-in-editor',
      configureServer(server) {
        // Register before Vite's internal middleware. Using the same Connect
        // mount inherits its case-insensitive prefix + '/', '.' or end boundary.
        // Never inspect the file query: even existsSync(UNC) can leak credentials.
        server.middlewares.use('/__open-in-editor', (_req, res) => {
          res.statusCode = 404
          res.setHeader('Content-Type', 'text/plain; charset=utf-8')
          res.end('Not found\n')
        })
      }
    }]
  }
})
