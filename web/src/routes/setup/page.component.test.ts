import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import SetupView from '$lib/SetupView.svelte';
import Page from './+page.svelte';
import { fakeServer } from '../../test/fake-server';
import { session } from '../../test/fixtures';

const later = '2099-01-01T00:00:00Z';
const proof = 'test-proof-'.padEnd(43, 'x');

describe('first administrator', () => {
  it('claims the setup and creates the account without keeping the proof or password', async () => {
    const server = fakeServer({
      'GET /api/v1/bootstrap/status': { state: 'unavailable' },
      'POST /api/v1/bootstrap/claim': () =>
        new Response(JSON.stringify({ state: 'claimed', expires_at: later }), { status: 201 }),
      'POST /api/v1/bootstrap/administrator': session()
    });
    const signedIn: string[] = [];
    const user = userEvent.setup();
    render(SetupView, { onauthenticated: (result) => signedIn.push(result.user.display_name) });

    await user.type(await screen.findByLabelText('Setup proof'), proof);
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await user.type(await screen.findByLabelText('Username'), 'ada');
    await user.type(screen.getByLabelText('Display name'), 'Ada');
    await user.type(screen.getByLabelText('Password'), 'long-test-password');
    await user.type(screen.getByLabelText('Confirm password'), 'long-test-password');
    await user.click(screen.getByRole('button', { name: 'Create administrator' }));

    await waitFor(() => expect(signedIn).toEqual(['Ada']));
    expect(server.calls('POST /api/v1/bootstrap/claim')[0].body).toEqual({ proof });
    expect([localStorage.length, sessionStorage.length]).toEqual([0, 0]);
  });

  it('refuses a setup address which carries anything after the path', async () => {
    window.history.replaceState({}, '', '/setup?proof=in-the-address');
    fakeServer();

    render(Page);

    expect(await screen.findByRole('heading', { name: 'Open the clean setup address' })).toBeTruthy();
    expect(screen.queryByLabelText('Setup proof')).toBeNull();
  });
});
