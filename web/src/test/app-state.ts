/** Stands in for SvelteKit's $app/state in component tests, which run without a router. */
export const page = {
  state: {},
  shallow: null,
  get url() {
    return new URL(window.location.href);
  }
};
