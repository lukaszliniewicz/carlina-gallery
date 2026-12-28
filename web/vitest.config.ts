import { svelte } from '@sveltejs/vite-plugin-svelte';
import { svelteTesting } from '@testing-library/svelte/vite';
import { defineConfig } from 'vitest/config';
import { compilerOptions } from './vite.config';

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
