import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import NextcloudSettings from './NextcloudSettings.svelte';
import { fakeServer, status, type RecordedRequest } from '../test/fake-server';
import { session } from '../test/fixtures';

const path = '/api/v1/admin/settings/nextcloud';

async function show(current: { url: string; own_network: boolean; accounts: number }, test: unknown = { version: '31.0.2' }) {
  const server = fakeServer({
    [`GET ${path}`]: current,
    [`PUT ${path}`]: ({ body }: RecordedRequest) => ({ ...(body as object), accounts: current.accounts }),
    [`POST ${path}/test`]: test
  });
  render(NextcloudSettings, { auth: session() });
  const address = screen.getByRole<HTMLInputElement>('textbox', { name: 'Address' });
  await waitFor(() => expect(address.closest('fieldset')?.disabled).toBe(false));
  return { server, address, user: userEvent.setup() };
}

describe('Nextcloud setting', () => {
  it('tests and saves a server', async () => {
    const { server, address, user } = await show({ url: '', own_network: false, accounts: 0 });
    await user.type(address, 'https://cloud.example.com/');
    await user.click(screen.getByRole('button', { name: 'Test the connection' }));
    expect((await screen.findByRole('status')).textContent).toBe('Connected to Nextcloud 31.0.2.');

    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('status')).textContent).toContain('Saved.');
    const chosen = { url: 'https://cloud.example.com', own_network: false };
    expect(server.requests.filter((request) => request.method !== 'GET').map((request) => request.body)).toEqual([chosen, chosen]);
  });

  it('says what to do when the address leads to the own network', async () => {
    const refused = status(422, { error: { code: 'nextcloud_private_address', message: 'private' } });
    const { address, user } = await show({ url: '', own_network: false, accounts: 0 }, refused);
    await user.type(address, 'https://cloud.home.example');
    await user.click(screen.getByRole('button', { name: 'Test the connection' }));
    expect((await screen.findByRole('alert')).textContent).toContain('Tick the box above');

    await user.click(screen.getByRole('checkbox', { name: /my own network/ }));
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says what it means to do without encryption', async () => {
    const { address, user } = await show({ url: '', own_network: true, accounts: 0 });
    await user.type(address, 'https://cloud.home.example');
    expect(screen.queryByText(/also passwords/)).toBeNull();
    await user.clear(address);
    await user.type(address, 'http://192.168.1.20/nextcloud');
    // A screen reader says it, and also reads it with the address.
    const notices = screen.getByText(/also passwords/).parentElement!;
    expect(notices.getAttribute('aria-live')).toBe('polite');
    expect(address.getAttribute('aria-describedby')?.split(' ')).toContain(notices.id);
  });

  it('warns before connected accounts are affected', async () => {
    const { address, user } = await show({ url: 'https://old.example.com', own_network: false, accounts: 2 });
    expect(screen.queryByText(/connected at the present address/)).toBeNull();
    await user.clear(address);
    expect(screen.getByText(/stops looking for new photos/)).toBeTruthy();
    await user.type(address, 'https://new.example.com');
    expect(screen.getByText(/2 accounts are connected at the present address/)).toBeTruthy();
  });

  it('reminds of the old accounts when Nextcloud is switched on again', async () => {
    const { address, user } = await show({ url: '', own_network: false, accounts: 1 });
    await user.type(address, 'https://cloud.example.com');
    expect(screen.getByText(/One account was connected before/)).toBeTruthy();
  });
});
