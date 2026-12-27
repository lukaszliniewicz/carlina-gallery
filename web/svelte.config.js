import adapter from '@sveltejs/adapter-static';
import { vitePreprocess } from '@sveltejs/vite-plugin-svelte';

const releaseRevision = process.env.CARLINA_RELEASE_REVISION ?? 'development';

if (!/^(?:development|[0-9a-f]{40})$/.test(releaseRevision)) {
  throw new Error('CARLINA_RELEASE_REVISION must be a full lowercase Git revision');
}

/** @type {import('@sveltejs/kit').Config} */
const config = {
  preprocess: vitePreprocess(),
  compilerOptions: {
    // Older syntax that still works. It is replaced along with the screens that use it.
    warningFilter: (warning) =>
      !['class_directive_deprecated', 'const_tag_deprecated', 'action_deprecated'].includes(warning.code)
  },
  kit: {
    adapter: adapter({
      fallback: 'index.html'
    }),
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
    version: {
      name: releaseRevision
    }
  }
};

export default config;
