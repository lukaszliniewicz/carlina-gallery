/** Stands in for SvelteKit's $app/navigation in component tests, which run without a router. */
export const goto = () => Promise.resolve();
export const beforeNavigate = () => undefined;
export const afterNavigate = () => undefined;
export const snapshot = () => undefined;
