/** Stands in for SvelteKit's $app/state in component tests, which run without a router. */
export const page = {
  state: {},
  shallow: null,
  get url() {
    return new URL(window.location.href);
  }
};

/** Whether the server has a newer version than the page. */
export const updated = { current: false };
