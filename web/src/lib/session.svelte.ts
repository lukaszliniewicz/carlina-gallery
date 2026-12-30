import {
  APIError,
  firstAccount,
  getPublicConfig,
  getSession,
  logout,
  whenRefused,
  type AuthenticatedSession,
  type PublicConfig
} from './auth';
import { previewStore } from './previews.svelte';

/** `closed` is a new gallery in which the first account can no longer be created. */
export type Phase = 'opening' | 'unreachable' | 'setup' | 'closed' | 'signed out' | 'signed in';

const withoutSession = { needed: 'setup', closed: 'closed', there: 'signed out' } as const;

/** How long the gallery has for its first answers. After that the page tries again. */
const patience = 30_000;

/** Who is using the gallery, and what this gallery can do. There is one for the whole page. */
class Session {
  phase = $state<Phase>('opening');
  config = $state.raw<PublicConfig>();
  current = $state.raw<AuthenticatedSession>();
  /** The gallery has signed the person out, so they should learn why they see the sign-in page. */
  expired = $state(false);
  private opening?: Promise<void>;
  /** How often the session has been read again. Only the latest answer counts. */
  private asked = 0;
  /** The session that is being ended. Somebody can have signed in again before that is done. */
  private leaving?: { token: string; done: Promise<void> };

  /** Who only sees rough places cannot correct them, in one library or in all. The gallery decides about each photo. */
  mayPlace(library?: string) {
    return this.current?.memberships.some(({ library_id, role, location_precision }) =>
      (!library || library_id === library) && role !== 'viewer' && location_precision === 'exact') ?? false;
  }

  /** Viewers only look. */
  mayChange(library: string) {
    return this.current?.memberships.some(({ library_id, role }) => library_id === library && role !== 'viewer') ?? false;
  }

  /** Otherwise some files are not for this person, because they say exactly where a photo was taken. */
  seesAllPlaces() {
    return this.current?.memberships.every(({ location_precision }) => location_precision === 'exact') ?? false;
  }

  /** Whether this person can connect folders with photos. */
  mayAddFolders() {
    return Boolean(this.config?.source_management_enabled && this.current?.memberships.some(({ role }) => role !== 'viewer'));
  }

  /** The page tries again by itself, and somebody can ask for that as well. */
  open() {
    return (this.opening ??= this.find().finally(() => (this.opening = undefined)));
  }

  private async find() {
    const under = new AbortController();
    const fetcher: typeof fetch = (input, init) => fetch(input, { ...init, signal: under.signal });
    const late = setTimeout(() => under.abort(), patience);
    try {
      const [config, found] = await Promise.all([getPublicConfig(fetcher), getSession(fetcher)]);
      this.config = config;
      if (found.authenticated) this.signedIn(found);
      else this.phase = withoutSession[await firstAccount(fetcher)];
    } catch {
      // An answer to this attempt that comes late would take away the cookies of somebody who has signed in since then.
      under.abort();
      this.phase = 'unreachable';
    } finally {
      clearTimeout(late);
    }
  }

  signedIn(session: AuthenticatedSession) {
    this.current = session;
    this.expired = false;
    this.phase = 'signed in';
    previewStore.signedIn(session.csrf_token);
  }

  /** After something has changed what this person may do. */
  async refresh() {
    const turn = ++this.asked;
    const id = this.current?.session.id;
    const found = await getSession().catch(() => undefined);
    // Somebody can have signed in again before the answer came.
    if (found?.authenticated && turn === this.asked && this.current && this.current.session.id === id) this.signedIn(found);
  }

  /** After something has changed what this gallery can do. */
  async refreshConfig() {
    this.config = await getPublicConfig().catch(() => this.config);
  }

  /** The server does not accept the session any more. */
  expire() {
    if (this.phase !== 'signed in') return;
    this.leave();
    this.expired = true;
  }

  signOut() {
    const token = this.current?.csrf_token;
    if (!token) return this.leaving?.done ?? Promise.resolve();
    if (this.leaving?.token === token) return this.leaving.done;
    const leaving = { token, done: this.end(token).finally(() => {
      if (this.leaving === leaving) this.leaving = undefined;
    }) };
    this.leaving = leaving;
    return leaving.done;
  }

  private async end(token: string) {
    try {
      await logout(token);
    } catch (error) {
      if (!(error instanceof APIError && error.status === 401)) throw error;
    }
    if (this.current?.csrf_token !== token) return;
    this.leave();
    this.expired = false;
  }

  private leave() {
    this.current = undefined;
    this.phase = 'signed out';
    previewStore.signedIn('');
  }
}

export const session = new Session();
whenRefused(() => {
  const token = session.current?.csrf_token;
  // Somebody can have signed in again before the answer came.
  return () => {
    if (token && session.current?.csrf_token === token) session.expire();
  };
});
