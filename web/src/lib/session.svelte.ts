import {
  administratorNeeded,
  APIError,
  getPublicConfig,
  getSession,
  logout,
  whenRefused,
  type AuthenticatedSession,
  type PublicConfig
} from './auth';
import { previewStore } from './previews.svelte';

export type Phase = 'opening' | 'unreachable' | 'setup' | 'signed out' | 'signed in';

/** Who is using the gallery, and what this gallery can do. There is one for the whole page. */
class Session {
  phase = $state<Phase>('opening');
  config = $state.raw<PublicConfig>();
  current = $state.raw<AuthenticatedSession>();
  /** The gallery has signed the person out, so they should learn why they see the sign-in page. */
  expired = $state(false);
  private opening?: Promise<void>;
  private leaving?: Promise<void>;

  /** The page tries again by itself, and somebody can ask for that as well. */
  open() {
    return (this.opening ??= this.find().finally(() => (this.opening = undefined)));
  }

  private async find() {
    const under = new AbortController();
    const fetcher: typeof fetch = (input, init) => fetch(input, { ...init, signal: under.signal });
    try {
      const [config, found] = await Promise.all([getPublicConfig(fetcher), getSession(fetcher)]);
      this.config = config;
      if (found.authenticated) this.signedIn(found);
      else this.phase = (await administratorNeeded()) ? 'setup' : 'signed out';
    } catch {
      // An answer to this attempt that comes late would take away the cookies of somebody who has signed in since then.
      under.abort();
      this.phase = 'unreachable';
    }
  }

  signedIn(session: AuthenticatedSession) {
    this.current = session;
    this.expired = false;
    this.phase = 'signed in';
    previewStore.signedIn(session.csrf_token);
  }

  /** The server does not accept the session any more. */
  expire() {
    if (this.phase !== 'signed in') return;
    this.leave();
    this.expired = true;
  }

  signOut() {
    return (this.leaving ??= this.end().finally(() => (this.leaving = undefined)));
  }

  private async end() {
    if (!this.current) return;
    try {
      await logout(this.current.csrf_token);
    } catch (error) {
      if (!(error instanceof APIError && error.status === 401)) throw error;
    }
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
