import { fileURLToPath } from 'node:url';
import { svelte } from '@sveltejs/vite-plugin-svelte';
import { svelteTesting } from '@testing-library/svelte/vite';
import { defineConfig } from 'vitest/config';

export default defineConfig({
  test: {
    projects: [
      {
        test: {
          name: 'node',
          environment: 'node',
          include: ['src/**/*.test.ts'],
          exclude: ['src/**/*.component.test.ts']
        }
      },
      {
        plugins: [svelte(), svelteTesting()],
        resolve: { alias: { $lib: fileURLToPath(new URL('./src/lib', import.meta.url)) } },
        test: {
          name: 'components',
          environment: 'jsdom',
          include: ['src/**/*.component.test.ts'],
          setupFiles: ['src/test/setup.ts'],
          // A first render compiles large screens, which is slow on a busy machine.
          testTimeout: 15_000
        }
      }
    ]
  }
});
