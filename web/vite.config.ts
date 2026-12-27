import { readFileSync } from 'node:fs';
import { sveltekit } from '@sveltejs/kit/vite';
import { defineConfig } from 'vite';

export default defineConfig({
  plugins: [
    sveltekit(),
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
  server: {
    proxy: {
      '/api': {
        target: process.env.CARLINA_DEV_API ?? 'http://127.0.0.1:8088',
        changeOrigin: false
      }
    }
  }
});
