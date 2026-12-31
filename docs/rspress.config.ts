import { join } from 'node:path';
import { defineConfig } from '@rspress/core';
import mermaid from 'rspress-plugin-mermaid';

const siteOrigin = 'https://devastion.github.io';
const base = '/anti-fraud-go/';
const repository = 'https://github.com/devastion/anti-fraud-go';
const benchmarkResults = `${siteOrigin}${base}benchmarks/`;

export default defineConfig({
  root: join(import.meta.dirname, 'content'),
  outDir: join(import.meta.dirname, 'doc_build'),
  globalStyles: join(import.meta.dirname, 'styles.css'),
  base,
  siteOrigin,
  title: 'Anti-fraud API',
  description: 'Payment-risk decisions from player activity, served by one Go process and SQLite.',
  icon: '/icon.svg',
  route: { cleanUrls: false },
  sitemap: true,
  llms: true,
  webMcp: false,
  markdown: {
    link: { checkDeadLinks: true, checkAnchors: true },
  },
  plugins: [mermaid()],
  themeConfig: {
    nav: [
      { text: 'API', link: '/api' },
      { text: 'Architecture', link: '/ARCHITECTURE' },
      { text: 'Benchmark results', link: benchmarkResults },
    ],
    sidebar: {
      '/': [
        {
          text: 'Start',
          items: [
            { text: 'Overview', link: '/' },
            { text: 'API', link: '/api' },
          ],
        },
        {
          text: 'Design',
          items: [
            { text: 'Architecture', link: '/ARCHITECTURE' },
            { text: 'Decisions', link: '/ADR' },
          ],
        },
        {
          text: 'Operations',
          items: [
            { text: 'Testing', link: '/TESTING' },
            { text: 'Benchmark guide', link: '/BENCHMARK' },
          ],
        },
      ],
    },
    socialLinks: [{ icon: 'github', mode: 'link', content: repository }],
  },
});
