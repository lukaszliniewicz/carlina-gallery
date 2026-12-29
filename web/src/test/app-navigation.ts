/** Stands in for SvelteKit's $app/navigation in component tests, which run without a router. */
export const goto = () => Promise.resolve();
export const beforeNavigate = () => undefined;
export const afterNavigate = () => undefined;

type Kept<T> = { id?: string; capture: () => T; restore: (before: T) => void };
/** What the pages would keep for the way back */
export const snapshots = new Map<string | undefined, Kept<unknown>>();
export const snapshot = <T>(kept: Kept<T>) => void snapshots.set(kept.id, kept as Kept<unknown>);
