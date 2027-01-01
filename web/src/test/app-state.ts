import { createSubscriber } from 'svelte/reactivity';

let changed = () => {};
const follow = createSubscriber((update) => {
  changed = update;
});

/** Stands in for SvelteKit's $app/state in component tests, which run without a router. */
export const page = {
  state: {},
  shallow: null,
  get url() {
    follow();
    return new URL(window.location.href);
  }
};

/** Goes to another page, while what is on the screen stays. */
export function visit(address: string) {
  window.history.replaceState({}, '', address);
  changed();
}

/** Whether the server has a newer version than the page. */
export const updated = { current: false };
