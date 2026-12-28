import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import AccountView from './AccountView.svelte';
import { fakeServer, status } from '../test/fake-server';
import { library, session, uuid } from '../test/fixtures';

const now = '2026-08-04T12:00:00Z';
const source = {
  id: uuid(400),
  source_binding_id: uuid(401),
  kind: 'local_readonly',
  library_id: library.library_id,
  library_key: library.library_key,
  library_name: library.library_name,
  state: 'active',
  status: { checked_at: now, photos: 0, waiting: 0, failed: 0 },
  revision: 1,
  authority_revision: 1,
  created_at: now,
  updated_at: now,
  root_reference: 'family',
  root_label: 'Family archive'
};

describe('account sources', () => {
  it('keeps the list on screen while it is loaded again', async () => {
    let release = () => {};
    let loads = 0;
    fakeServer({
      [`GET /api/v1/sources/${source.id}/selection`]: status(503),
      'GET /api/v1/sources': async () => {
        if (++loads > 1) await new Promise<void>((resolve) => (release = resolve));
        return { sources: [source] };
      }
    });
    const user = userEvent.setup();
    render(AccountView, {
      auth: session({ user: { system_role: 'user' } }),
      nextcloudEnabled: false,
      sourceEnabled: true
    });
    await screen.findByText('Family archive');
    const refresh = screen.getByRole<HTMLButtonElement>('button', { name: 'Refresh' });

    await user.click(refresh);

    expect(refresh.disabled).toBe(true);
    expect(screen.getByText('Family archive')).toBeTruthy();
    expect(screen.queryByText('Loading sources…')).toBeNull();
    release();
    await waitFor(() => expect(refresh.disabled).toBe(false));
  });

  it('says what is going on with a source', async () => {
    fakeServer({
      [`GET /api/v1/sources/${source.id}/selection`]: status(503),
      'GET /api/v1/sources': {
        sources: [
          { ...source, status: { checking: { folders_left: 1240 } } },
          { ...source, id: uuid(402), status: { checked_at: now, unavailable: { since: now, reason: 'folder_empty' } } }
        ]
      },
      [`GET /api/v1/sources/${uuid(402)}/selection`]: status(503)
    });
    render(AccountView, { auth: session({ user: { system_role: 'user' } }), nextcloudEnabled: false, sourceEnabled: true });
    expect(await screen.findByText(/Checking, .*1.?240 folders to go/)).toBeTruthy();
    expect(screen.getByText(/Not reachable since .*: the folder is empty/)).toBeTruthy();
  });
});
