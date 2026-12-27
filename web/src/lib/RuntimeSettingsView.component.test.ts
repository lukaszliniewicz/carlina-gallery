import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import RuntimeSettingsView from './RuntimeSettingsView.svelte';
import { fakeServer, status } from '../test/fake-server';
import { library, session, uuid } from '../test/fixtures';

const settings = '/api/v1/admin/settings/runtime';
const revision = {
  revision_id: uuid(500),
  creation_sequence: 1,
  created_at: '2026-08-04T12:00:00Z',
  adapter_available: false,
  validation: { state: 'unvalidated' },
  providers: []
};

describe('connecting image search', () => {
  it('sends the service key once and keeps it nowhere', async () => {
    const key = 'test-service-key-'.padEnd(40, 'x');
    let staged = false;
    const analysis = `/api/v1/libraries/${library.library_id}/analysis`;
    const server = fakeServer({
      // The photo description settings further down the screen are not part of this task.
      [`GET ${analysis}/options`]: status(503),
      [`GET ${analysis}/runs`]: status(503),
      'GET /api/v1/gallery/timeline': status(503),
      [`GET ${settings}`]: () => ({
        activation_generation: 0,
        adapter_available: false,
        revisions: [],
        ...(staged ? { latest_revision_id: revision.revision_id } : {})
      }),
      [`POST ${settings}/initial`]: () => {
        staged = true;
        return revision;
      },
      [`GET ${settings}/revisions/${revision.revision_id}`]: revision
    });
    const user = userEvent.setup();
    render(RuntimeSettingsView, { auth: session(), runtimeSettingsEnabled: true });
    await user.click(await screen.findByText('Advanced: connect an existing local service'));
    const field = screen.getByLabelText<HTMLInputElement>('CPU service key');
    await user.type(field, key);

    await user.click(screen.getByRole('button', { name: 'Save provider profile' }));

    await waitFor(() => expect(server.calls(`POST ${settings}/initial`)).toHaveLength(1));
    expect(JSON.stringify(server.calls(`POST ${settings}/initial`)[0].body)).toContain(key);
    await waitFor(() => expect(screen.queryByDisplayValue(key)).toBeNull());
    expect([localStorage.length, sessionStorage.length]).toEqual([0, 0]);
    expect(window.location.href).not.toContain(key);
  });
});
