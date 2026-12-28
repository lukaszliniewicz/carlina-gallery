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

  async open() {
    try {
      const config = await getPublicConfig();
      const found = await getSession();
      this.config = config;
      if (found.authenticated) this.signedIn(found);
      else this.phase = (await administratorNeeded()) ? 'setup' : 'signed out';
    } catch {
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

  async signOut() {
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
whenRefused(() => session.expire());
