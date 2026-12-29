import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import type { PublicConfig } from '../auth';
import { session } from '../session.svelte';
import { deviceName } from './accounts';
import MyAccount from './MyAccount.svelte';

const firefox = 'Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:146.0) Gecko/20100101 Firefox/146.0';
const safari = 'Mozilla/5.0 (iPhone; CPU iPhone OS 20_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/20.1 Mobile/15E148 Safari/604.1';
const edge = 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36 Edg/142.0.0.0';
const chrome = 'Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Mobile Safari/537.36';

const account = {
  id: 'nc', provider: 'nextcloud', server_url: 'https://cloud.example.com', external_subject: 'ada', login_name: 'ada', capabilities: {},
  state: 'reauthorization_required', created_at: '2026-12-01T10:00:00Z', verified_at: '2026-12-01T10:00:00Z', updated_at: '2026-12-01T10:00:00Z'
};

const device = (id: string, browser: string, current = false) => ({ id, browser, current, signed_in: '2026-12-01T10:00:00Z', last_seen: '2026-12-20T10:00:00Z' });

function show(devices = [device('here', firefox, true), device('phone', safari), device('tablet', chrome)]) {
  const server = fakeServer({
    'GET /api/v1/account/devices': { devices },
    'POST /api/v1/account/devices/sign-out': status(204),
    'POST /api/v1/account/password': status(204)
  });
  render(MyAccount, { auth: signedIn(), config: {} as PublicConfig });
  return { server, user: userEvent.setup() };
}

beforeEach(() => session.signedIn(signedIn()));

describe('my account', () => {
  it('names devices by their browser and system', () => {
    expect([firefox, safari, edge, chrome, 'Photo frame/1.0', ''].map(deviceName)).toEqual([
      'Firefox on Windows', 'Safari on iPhone', 'Edge on Windows', 'Chrome on Android', 'Unknown device', 'Unknown device'
    ]);
  });

  it('signs out one device, or all others', async () => {
    const { server, user } = show();
    const [here, phone] = await screen.findAllByRole('listitem');
    expect(here.textContent).toMatch(/Firefox on Windows\s*This device/);
    expect(within(here).queryByRole('button')).toBeNull();
    expect(phone.textContent).toMatch(/Last used 20 December 2026/);
    await user.click(screen.getByRole('button', { name: 'Sign out Safari on iPhone' }));
    await user.click(screen.getByRole('button', { name: 'Sign out everywhere else' }));
    await waitFor(() => expect(server.calls('POST /api/v1/account/devices/sign-out').map(({ body }) => body)).toEqual([{ id: 'phone' }, {}]));
    expect(server.calls('GET /api/v1/account/devices')).toHaveLength(3);
  });

  it('keeps the newest list of devices, whichever answer comes last', async () => {
    const { promise, resolve } = Promise.withResolvers<Response>();
    const answers = [() => promise, () => ({ devices: [device('here', firefox, true)] })];
    const server = fakeServer({ 'GET /api/v1/account/devices': () => answers.shift()!(), 'POST /api/v1/account/password': status(204) });
    render(MyAccount, { auth: signedIn(), config: {} as PublicConfig });
    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: 'Change password' }));
    await user.type(screen.getByLabelText('Present password'), 'the present password');
    for (const field of ['New password', 'Repeat the new password']) await user.type(screen.getByLabelText(field), 'a new long password');
    await user.click(screen.getByRole('button', { name: 'Change password' }));
    await waitFor(() => expect(screen.getAllByRole('listitem')).toHaveLength(1));
    resolve(Response.json({ devices: [device('here', firefox, true), device('phone', safari)] }));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.getAllByRole('listitem')).toHaveLength(1);
    expect(server.calls('GET /api/v1/account/devices')).toHaveLength(2);
  });

  it('says when the browser cannot remember the language', async () => {
    const { user } = show();
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new DOMException('blocked', 'SecurityError'); });
    const choice = screen.getByRole<HTMLSelectElement>('combobox', { name: 'Language' });
    await user.selectOptions(choice, 'Polski');
    vi.restoreAllMocks();
    expect(screen.getByRole('alert').textContent).toContain('the language stays as it is');
    expect(choice.value).toBe('en');
  });

  it('says when Nextcloud has to be connected again', async () => {
    fakeServer({ 'GET /api/v1/account/devices': { devices: [] }, 'GET /api/v1/connectors': { connectors: [account] } });
    render(MyAccount, { auth: signedIn(), config: { nextcloud_linking_enabled: true } as PublicConfig });
    expect(await screen.findByText(/until you connect it again/)).toBeTruthy();
  });

  it('keeps an account that was connected while the list was still on its way', async () => {
    const { promise, resolve } = Promise.withResolvers<unknown>();
    vi.stubGlobal('open', () => null);
    fakeServer({
      'GET /api/v1/account/devices': { devices: [] }, 'GET /api/v1/connectors': () => promise,
      'POST /api/v1/connectors/nextcloud/flows': { flow_id: 'f', intent: 'link', login_url: 'https://cloud.example.com/login', expires_at: '2099-01-01T00:00:00Z', browser_secret: 's' },
      'POST /api/v1/connectors/nextcloud/flows/f/poll': { state: 'completed', connector: { ...account, state: 'active' } }
    });
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime.bind(vi) });
      render(MyAccount, { auth: signedIn(), config: { nextcloud_linking_enabled: true } as PublicConfig });
      await user.click(screen.getByRole('button', { name: 'Connect Nextcloud' }));
      await vi.advanceTimersByTimeAsync(3000);
      expect(screen.getByText('ada is connected.')).toBeTruthy();
      resolve({ connectors: [account, { ...account, id: 'other', login_name: 'ben', state: 'active' }] });
      await vi.advanceTimersByTimeAsync(10);
      expect(screen.getByText('ben')).toBeTruthy();
      expect(screen.getAllByText('ada', { selector: 'strong' })).toHaveLength(1);
      expect(screen.queryByText(/until you connect it again/)).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it('changes the password', async () => {
    const { server, user } = show();
    await user.click(screen.getByRole('button', { name: 'Change password' }));
    await user.type(screen.getByLabelText('Present password'), 'the present password');
    await user.type(screen.getByLabelText('New password'), 'a new long password');
    await user.type(screen.getByLabelText('Repeat the new password'), 'another long password');
    await user.click(screen.getByRole('button', { name: 'Change password' }));
    expect(screen.getByRole('alert').textContent).toBe('The two passwords are different.');
    expect(server.calls('POST /api/v1/account/password')).toEqual([]);

    server.on('POST /api/v1/account/password', status(403, { error: { code: 'wrong_password', message: 'No.' } }));
    await user.clear(screen.getByLabelText('Repeat the new password'));
    await user.type(screen.getByLabelText('Repeat the new password'), 'a new long password');
    await user.click(screen.getByRole('button', { name: 'Change password' }));
    expect((await screen.findByRole('alert')).textContent).toMatch(/^The present password is wrong\./);

    server.on('POST /api/v1/account/password', status(204));
    await user.click(screen.getByRole('button', { name: 'Change password' }));
    expect((await screen.findByRole('status')).textContent).toMatch(/^Your password is changed\./);
    expect(server.calls('POST /api/v1/account/password').at(-1)?.body).toEqual({ present: 'the present password', next: 'a new long password' });
    expect(screen.queryByLabelText('Present password')).toBeNull();
    await waitFor(() => expect(server.calls('GET /api/v1/account/devices')).toHaveLength(2));
  });
});
