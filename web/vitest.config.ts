import { fileURLToPath } from 'node:url';
import { svelte } from '@sveltejs/vite-plugin-svelte';
import { svelteTesting } from '@testing-library/svelte/vite';
import { defineConfig } from 'vitest/config';
import { compilerOptions } from './vite.config';

// The pages show times as in the place where somebody is, and the tests expect one place.
process.env.TZ = 'UTC';

/** Component tests run without SvelteKit, so its modules have stand-ins. */
const standIn = (name: string) => fileURLToPath(new URL(`./src/test/${name}.ts`, import.meta.url));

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
        plugins: [svelte({ compilerOptions }), svelteTesting()],
        resolve: { alias: { '$app/state': standIn('app-state'), '$app/navigation': standIn('app-navigation') } },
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
