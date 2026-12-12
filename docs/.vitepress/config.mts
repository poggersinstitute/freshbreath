import { defineConfig } from 'vitepress'
import llms from 'vitepress-plugin-llms'
import type MarkdownIt from 'markdown-it'

// Episodes are plain Markdown. Two small markdown-it rules give them their
// tutorial shape, so the source stays free of wrapper components:
//
// * Every `## Heading` starts a "beat": one section of an episode, which the
//   theme shows as an icon on that episode's desktop. The section from that
//   heading up to the next one is wrapped in <Beat>, and sorted into three
//   slots, like laundry into baskets:
//     - default: the prose, Say boxes, tips and details (the notes window)
//     - app:     any <SomethingSim> (gets its own window, like a browser)
//     - sticky:  a `::: info` "Think of it like…" (a sticky note)
//   The theme decides whether the baskets become separate windows or get
//   poured back into one, depending on how much desk there is.
//   Content above the first `##` is left alone.
//   A page with `beats: false` in its frontmatter is left as one plain page.
//
// * A paragraph that starts with `@you`, `@claude` or `@admin` gets a
//   speaker badge. In an ordered list those become the You/Claude step lists,
//   and inside <ChatSim> they become a playable conversation.
function tutorialMarkdown(md: MarkdownIt) {
  md.core.ruler.push('beats', (state) => {
    if (state.env.frontmatter?.beats === false) return
    type Tok = (typeof state.tokens)[number]
    const tokens = state.tokens
    const html = (content: string) => {
      const t = new state.Token('html_block', '', 0)
      t.content = content
      return t
    }

    // Split the page into the part before the first h2, then one run per beat.
    const runs: Tok[][] = [[]]
    for (const t of tokens) {
      if (t.type === 'heading_open' && t.tag === 'h2') runs.push([])
      runs[runs.length - 1].push(t)
    }
    if (runs.length === 1) return

    const out: Tok[] = [...runs[0]]
    runs.slice(1).forEach((run, index) => {
      const title = run[1].content.replace(/"/g, '&quot;')
      const prose: Tok[] = [], app: Tok[] = [], sticky: Tok[] = []
      for (let i = 0; i < run.length; i++) {
        const t = run[i]
        // VitePress hands a self-closing component over as html_inline.
        const sim = (t.type === 'html_block' || t.type === 'html_inline') && t.content.match(/^\s*<([A-Z]\w*Sim)\b/)
        if (sim) {
          // A sim runs until its closing tag (ChatSim has markdown inside).
          const closed = (c: string) => /\/>\s*$/.test(c.trim()) || c.includes(`</${sim[1]}>`)
          app.push(t)
          while (!closed(run[i].content) && i + 1 < run.length) app.push(run[++i])
          continue
        }
        if (t.type === 'container_info_open') {
          let depth = 0
          for (; i < run.length; i++) {
            if (run[i].type === 'container_info_open') depth++
            if (run[i].type === 'container_info_close') depth--
            sticky.push(run[i])
            if (depth === 0) break
          }
          continue
        }
        prose.push(t)
      }
      out.push(html(`<Beat :index="${index}" title="${title}">\n<template v-slot:default>\n`), ...prose, html('</template>\n'))
      if (app.length) out.push(html('<template v-slot:app>\n'), ...app, html('</template>\n'))
      if (sticky.length) out.push(html('<template v-slot:sticky>\n'), ...sticky, html('</template>\n'))
      out.push(html('</Beat>\n'))
    })
    state.tokens = out
  })

  md.core.ruler.push('speakers', (state) => {
    for (const t of state.tokens) {
      if (t.type !== 'inline' || !t.children?.length) continue
      const first = t.children[0]
      const m = first.type === 'text' && first.content.match(/^@(you|claude|admin)\s+/)
      if (!m) continue
      const label = { you: 'You', claude: 'Claude', admin: 'Admin' }[m[1]]
      const badge = new state.Token('html_inline', '', 0)
      badge.content = `<span class="who ${m[1]}">${label}</span>`
      first.content = first.content.slice(m[0].length)
      t.children.unshift(badge)
    }
  })
}

// Where the site is served from. Locally that's the root; on GitHub Pages
// it's the repo's subpath, which the deploy workflow passes in.
const base = process.env.DOCS_BASE || '/'

export default defineConfig({
  base,
  lang: 'en-US',
  title: 'Fresh Breath',
  description: 'A personal app server for little tools that need auth, storage, and integrations.',

  cleanUrls: true,
  lastUpdated: true,

  head: [
    ['meta', { name: 'robots', content: 'index,follow' }],
    ['link', { rel: 'icon', type: 'image/svg+xml', href: `${base}logo.svg` }],
    ['link', { rel: 'preconnect', href: 'https://fonts.googleapis.com' }],
    ['link', { rel: 'preconnect', href: 'https://fonts.gstatic.com', crossorigin: '' }],
    ['link', {
      rel: 'stylesheet',
      href: 'https://fonts.googleapis.com/css2?family=IBM+Plex+Mono:wght@400;500;600&family=IBM+Plex+Sans:ital,wght@0,400;0,500;0,600;0,700;1,400&family=Patrick+Hand&family=Titan+One&display=swap'
    }],
    ['link', {
      rel: 'alternate',
      type: 'text/markdown',
      href: `${base}llms.txt`,
      title: 'LLM-readable documentation index'
    }]
  ],

  sitemap: {
    hostname: 'https://freshbreath.dev'
  },

  markdown: {
    theme: 'github-dark',
    config: tutorialMarkdown
  },

  vite: {
    plugins: [
      llms({
        title: 'Fresh Breath Docs',
        description: [
          'Starter guides and technical rundowns using Fresh Breath.',
          'If you are connected to a Fresh Breath MCP, use the `get_guides` tool',
          'to fetch precise documentation for the version you are running.'
        ].join(' ')
      })
    ],
    optimizeDeps: { exclude: ['sql.js'] }
  }
})
