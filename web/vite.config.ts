import { readFileSync } from 'node:fs';
import adapter from '@sveltejs/adapter-static';
import { sveltekit } from '@sveltejs/kit/vite';
import { defineConfig } from 'vite';

export const compilerOptions = {
  // Older syntax that still works. It is replaced along with the screens that use it.
  warningFilter: (warning: { code: string }) =>
    !['class_directive_deprecated', 'const_tag_deprecated', 'action_deprecated'].includes(warning.code)
};

export default defineConfig({
  plugins: [
    sveltekit({
      // Every address leads to the same page, which finds out what to show.
      adapter: adapter({ fallback: 'index.html' }),
      compilerOptions,
      csp: {
        mode: 'hash',
        directives: {
          'default-src': ['self'],
          'script-src': ['self'],
          'style-src': ['self', 'unsafe-inline'],
          'img-src': ['self', 'data:', 'blob:'],
          // The server's own policy narrows this to itself and the chosen map server.
          'connect-src': ['self', 'http:', 'https:'],
          'font-src': ['self', 'data:'],
          'object-src': ['none'],
          'base-uri': ['self']
        }
      },
      // The same source gives the same files, and an open page notices when it is out of date.
      version: { name: process.env.CARLINA_RELEASE_REVISION || 'development' }
    }),
    {
      name: 'carlina-maplibre-worker',
      apply: 'build',
      generateBundle() {
        for (const [fileName, sourcePath] of [
          [
            'vendor/maplibre-gl-worker-6.4.1.mjs',
            './node_modules/maplibre-gl/dist/maplibre-gl-worker.mjs'
          ],
          [
            'vendor/maplibre-gl-shared.mjs',
            './node_modules/maplibre-gl/dist/maplibre-gl-shared.mjs'
          ]
        ] as const) {
          this.emitFile({
            type: 'asset',
            fileName,
            source: readFileSync(new URL(sourcePath, import.meta.url))
          });
        }
      }
    }
  ],
  build: { license: { fileName: 'licences.md' } },
  server: {
    proxy: {
      '/api': {
        target: process.env.CARLINA_DEV_API ?? 'http://127.0.0.1:8088',
        changeOrigin: false
      }
    }
  }
});
