import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { createRawSnippet } from 'svelte';
import { beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { fakeServer, status, type RecordedRequest } from '../../test/fake-server';
import { config, library, session as signedIn, uuid } from '../../test/fixtures';
import Layout from '../../routes/setup/+layout.svelte';
import { session } from '../session.svelte';
import Look from './Look.svelte';
import More from './More.svelte';
import Where from './Where.svelte';

const goto = vi.hoisted(() => vi.fn());
vi.mock('$app/navigation', async (original) => ({ ...(await original()), goto }));

const account = { id: uuid(300), provider: 'nextcloud', server_url: 'http://nas.local:8080', login_name: 'ada', display_name: 'Ada', state: 'active' };
const added = { id: uuid(400), kind: 'nextcloud_dav', library_id: library.library_id, root_path: '/Photos', connector_display_name: 'Ada', status: { checking: { folders_left: 3 }, photos: 0, waiting: 12, failed: 0 } };
const refused = (code: string) => status(422, { error: { code, message: '' } });
const admin = signedIn();
/** The way that somebody opens, and what is in it */
const way = (name: string) => screen.findByRole('button', { name: new RegExp(`^${name}`) });

beforeEach(() => {
  goto.mockReset();
  localStorage.clear();
  session.config = { ...config, source_management_enabled: true, browser_upload_enabled: true };
  session.signedIn(admin);
});

/** An answer that comes when the test wants it. */
function later() {
  let come = (_: unknown) => {};
  const answer = new Promise((resolve) => (come = resolve));
  return { answer, come };
}

function person() {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  onTestFinished(() => void vi.useRealTimers());
  return userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
}

describe('where the photos are', () => {
  it('leads from an address out of the browser to a folder in Nextcloud, without the settings', async () => {
    let own = { url: '', own_network: false };
    let sources: unknown[] = [];
    const server = fakeServer({
      'GET /api/v1/sources': () => ({ sources }),
      'GET /api/v1/connectors': { connectors: [] },
      'GET /api/v1/config/public': () => ({ ...session.config, nextcloud_linking_enabled: own.url !== '' }),
      'GET /api/v1/admin/settings/nextcloud': { ...own, accounts: 0 },
      'POST /api/v1/admin/settings/nextcloud/test': ({ body }: RecordedRequest) => {
        const { url, own_network } = body as typeof own;
        if (url.startsWith('https:')) return refused(own_network ? 'nextcloud_unreachable' : 'nextcloud_private_address');
        return own_network ? { version: '33.0.2' } : refused('nextcloud_not_encrypted');
      },
      'PUT /api/v1/admin/settings/nextcloud': ({ body }: RecordedRequest) => ({ ...(own = body as typeof own), accounts: 0 }),
      'POST /api/v1/connectors/nextcloud/flows': { flow_id: 'f', intent: 'link', login_url: 'http://nas.local:8080/login', expires_at: '2099-01-01T00:00:00Z', browser_secret: 's' },
      'POST /api/v1/connectors/nextcloud/flows/f/poll': { state: 'completed', connector: account },
      [`POST /api/v1/connectors/nextcloud/${account.id}/directories`]: { path: '/Photos', directories: [] },
      'POST /api/v1/sources': () => {
        sources = [added];
        return { created: true, binding: added };
      }
    });
    vi.stubGlobal('open', () => null);
    const user = person();
    render(Where, { auth: admin, next: '/setup/previews' });
    expect((await screen.findByRole('link', { name: 'Go on without photos for now' })).getAttribute('href')).toBe('/setup/previews');
    await user.click(await way('In Nextcloud'));
    const address = await screen.findByRole<HTMLInputElement>('textbox', { name: 'Address of your Nextcloud' });
    await user.type(address, 'nas.local:8080/index.php/apps/files');
    await user.click(screen.getByRole('button', { name: 'Use this Nextcloud' }));

    // It is saved only after somebody has read what an address without encryption means.
    expect(await screen.findByText(/^Your Nextcloud answers only without encryption\./)).toBeTruthy();
    expect(screen.getByText(/^With http:\/\/, others in your network could read/)).toBeTruthy();
    expect(address.value).toBe('http://nas.local:8080');
    expect(server.calls('PUT /api/v1/admin/settings/nextcloud')).toHaveLength(0);
    await user.click(screen.getByRole('button', { name: 'Use this Nextcloud' }));
    expect(await screen.findByText(/^The gallery now works with the Nextcloud at nas\.local:8080\./)).toBeTruthy();
    expect(own).toEqual({ url: 'http://nas.local:8080', own_network: true });

    await user.click(screen.getByRole('button', { name: 'Connect Nextcloud' }));
    await vi.advanceTimersByTimeAsync(3_100);
    await user.click(await screen.findByRole('button', { name: 'Add “Photos”' }));
    const coming = await screen.findByRole('region', { name: 'These photos are coming in' });
    expect(within(coming).getByRole('listitem').textContent).toMatch(/Photos.*Nextcloud, Ada.*Looking for new photos, 12 on the way/);
    await waitFor(() => expect(document.activeElement).toBe(coming));
    expect(screen.getByRole('link', { name: 'Go on' }).getAttribute('href')).toBe('/setup/previews');
    expect(screen.queryByRole('link', { name: /without photos/ })).toBeNull();
  });

  it('says why “localhost” does not lead to Nextcloud, and what is wrong with other addresses', async () => {
    const server = fakeServer({
      'GET /api/v1/sources': { sources: [] },
      'GET /api/v1/admin/settings/nextcloud': { url: '', own_network: false, accounts: 0 },
      'POST /api/v1/admin/settings/nextcloud/test': ({ body }: RecordedRequest) => refused((body as { own_network: boolean }).own_network ? 'nextcloud_public_address' : 'nextcloud_not_encrypted')
    });
    const user = userEvent.setup();
    render(Where, { auth: admin, next: '/' });
    await user.click(await way('In Nextcloud'));
    const address = await screen.findByRole('textbox', { name: 'Address of your Nextcloud' });
    await user.type(address, 'http://localhost:8080{Enter}');
    expect((await screen.findByRole('alert')).textContent).toMatch(/^The gallery runs in a container/);
    expect(server.calls('POST /api/v1/admin/settings/nextcloud/test')).toHaveLength(0);
    await user.clear(address);
    await user.type(address, 'http://cloud.example.com{Enter}');
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe('An address with http:// only works in your own network. Use https:// for this one.'));
  });

  it('says what another address means for accounts from before, and waits until it knows of them', async () => {
    const server = fakeServer({ 'GET /api/v1/sources': { sources: [] }, 'GET /api/v1/admin/settings/nextcloud': status(503) });
    const user = person();
    render(Where, { auth: admin, next: '/' });
    await user.click(await way('In Nextcloud'));
    await user.type(await screen.findByRole('textbox', { name: 'Address of your Nextcloud' }), 'cloud.example.com{Enter}');
    expect(await screen.findByText(/The gallery tries again by itself/)).toBeTruthy();
    const use = screen.getByRole<HTMLButtonElement>('button', { name: 'Use this Nextcloud' });
    expect(use.disabled).toBe(true);
    server.on('GET /api/v1/admin/settings/nextcloud', { url: '', own_network: true, accounts: 3 });
    await vi.advanceTimersByTimeAsync(5_100);
    expect(await screen.findByText(/^3 accounts were connected before\..*Everyone then connects again\.$/)).toBeTruthy();
    expect(use.disabled).toBe(false);
    expect(screen.queryByText(/The gallery tries again by itself/)).toBeNull();
  });

  it('keeps no address for somebody who has closed this meanwhile', async () => {
    const { answer, come } = later();
    const server = fakeServer({
      'GET /api/v1/sources': { sources: [] },
      'GET /api/v1/admin/settings/nextcloud': { url: '', own_network: false, accounts: 0 },
      'POST /api/v1/admin/settings/nextcloud/test': () => answer
    });
    const user = userEvent.setup();
    render(Where, { auth: admin, next: '/' });
    await user.click(await way('In Nextcloud'));
    await user.type(await screen.findByRole('textbox', { name: 'Address of your Nextcloud' }), 'https://cloud.example.com');
    await user.click(screen.getByRole('button', { name: 'Use this Nextcloud' }));
    await waitFor(() => expect(server.calls('POST /api/v1/admin/settings/nextcloud/test')).toHaveLength(1));
    await user.click(await way('In Nextcloud'));
    come({ version: '33.0.2' });
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(server.calls('PUT /api/v1/admin/settings/nextcloud')).toHaveLength(0);
  });

  it('says how the gallery gets a folder of the server, and shows it as soon as it is there', async () => {
    const server = fakeServer({
      'GET /api/v1/sources': { sources: [] },
      'GET /api/v1/sources/local-roots': { roots: [] },
      'POST /api/v1/sources/local-roots/family/directories': { path: '/', directories: [] }
    });
    const user = person();
    render(Where, { auth: admin, next: '/' });
    await user.click(await way('In a folder on this server'));
    await user.type(await screen.findByRole('textbox', { name: 'Folder on the server' }), '/srv/Family');
    expect(screen.getByText(/source: '\/srv\/Family'/)).toBeTruthy();
    // While the gallery starts anew, it does not answer.
    server.on('GET /api/v1/sources/local-roots', status(502));
    await vi.advanceTimersByTimeAsync(4_100);
    expect(screen.getByText('docker compose up --detach')).toBeTruthy();
    server.on('GET /api/v1/sources/local-roots', { roots: [{ id: 'family', label: 'Family' }] });
    await vi.advanceTimersByTimeAsync(4_100);
    expect(await screen.findByRole('button', { name: 'Add all of it' })).toBeTruthy();
  });

  it('offers people only what they can do themselves', async () => {
    fakeServer({ 'GET /api/v1/sources': { sources: [] } });
    const auth = signedIn({ user: { system_role: 'user' } });
    render(Where, { auth, next: '/' });
    expect((await screen.findAllByRole('button')).map(({ textContent }) => textContent)).toEqual([expect.stringContaining('On the device in front of you')]);
    session.config = { ...session.config!, nextcloud_linking_enabled: true };
    expect(await way('In Nextcloud')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /on this server/ })).toBeNull();
  });
});

describe('how the photos look', () => {
  const path = '/api/v1/admin/settings/previews';
  const usual = { format: 'jpeg', quality: 'balanced', large_in_advance: false, waiting: 0, failed: 0, others: 0, photos: 900 };

  it('makes the first previews again in the way that somebody has chosen', async () => {
    const server = fakeServer({
      [`GET ${path}`]: usual, [`GET ${path}/choices`]: { photos: 0, ready: 0, measured: false, free_bytes: 1e12, choices: [] },
      [`PUT ${path}`]: ({ body }: RecordedRequest) => ({ ...usual, ...(body as object), others: 40 }), [`POST ${path}/remake`]: { ...usual, format: 'jxl', waiting: 40 }
    });
    const user = userEvent.setup();
    render(Look, { auth: admin, next: '/setup/more' });
    const jxl = await screen.findByRole('radio', { name: /^JPEG XL/ });
    await waitFor(() => expect(jxl.closest('fieldset')?.disabled).toBe(false));
    await user.click(jxl);
    server.on(`POST ${path}/remake`, status(503));
    await user.click(screen.getByRole('button', { name: 'Go on' }));
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(goto).not.toHaveBeenCalled();
    server.on(`POST ${path}/remake`, { ...usual, format: 'jxl', waiting: 40 });
    await user.click(screen.getByRole('button', { name: 'Go on' }));
    await waitFor(() => expect(goto).toHaveBeenCalledWith('/setup/more'));
    expect(server.calls(`POST ${path}/remake`)).toHaveLength(2);
  });

  it('makes them again also if the answer to the choice got lost', async () => {
    let now = usual;
    const server = fakeServer({
      [`GET ${path}`]: () => now, [`GET ${path}/choices`]: { photos: 0, ready: 0, measured: false, free_bytes: 1e12, choices: [] },
      [`PUT ${path}`]: ({ body }: RecordedRequest) => {
        now = { ...usual, ...(body as object), others: 40 };
        return status(502);
      },
      [`POST ${path}/remake`]: { ...usual, format: 'jxl', waiting: 40 }
    });
    const user = person();
    render(Look, { auth: admin, next: '/setup/more' });
    const jxl = await screen.findByRole('radio', { name: /^JPEG XL/ });
    await waitFor(() => expect(jxl.closest('fieldset')?.disabled).toBe(false));
    await user.click(jxl);
    await user.click(screen.getByRole('button', { name: 'Go on' }));
    expect(await screen.findByRole('alert')).toBeTruthy();
    await vi.advanceTimersByTimeAsync(5_100);
    await user.click(screen.getByRole('button', { name: 'Go on' }));
    await waitFor(() => expect(goto).toHaveBeenCalledWith('/setup/more'));
    expect(server.calls(`PUT ${path}`)).toHaveLength(1);
    expect(server.calls(`POST ${path}/remake`)).toHaveLength(1);
  });

  it('does not take somebody along who has gone elsewhere meanwhile', async () => {
    const { answer, come } = later();
    const server = fakeServer({
      [`GET ${path}`]: usual, [`GET ${path}/choices`]: { photos: 0, ready: 0, measured: false, free_bytes: 1e12, choices: [] }, [`PUT ${path}`]: () => answer,
      [`POST ${path}/remake`]: { ...usual, format: 'jxl', waiting: 40 }
    });
    const user = userEvent.setup();
    const { unmount } = render(Look, { auth: admin, next: '/setup/more' });
    const jxl = await screen.findByRole('radio', { name: /^JPEG XL/ });
    await waitFor(() => expect(jxl.closest('fieldset')?.disabled).toBe(false));
    await user.click(jxl);
    await user.click(screen.getByRole('button', { name: 'Go on' }));
    unmount();
    come({ ...usual, format: 'jxl', others: 40 });
    // What they have chosen is done all the same.
    await waitFor(() => expect(server.calls(`POST ${path}/remake`)).toHaveLength(1));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(goto).not.toHaveBeenCalled();
  });

  it('leaves the previews of a large library as they are', async () => {
    const server = fakeServer({
      [`GET ${path}`]: { ...usual, photos: 88_000 }, [`GET ${path}/choices`]: { photos: 88_000, ready: 88_000, measured: true, free_bytes: 1e12, choices: [] },
      [`PUT ${path}`]: ({ body }: RecordedRequest) => ({ ...usual, ...(body as object), others: 88_000 })
    });
    render(Look, { auth: admin, next: '/setup/more' });
    const jxl = await screen.findByRole('radio', { name: /^JPEG XL/ });
    await waitFor(() => expect(jxl.closest('fieldset')?.disabled).toBe(false));
    const user = userEvent.setup();
    await user.click(jxl);
    await user.click(screen.getByRole('button', { name: 'Go on' }));
    await waitFor(() => expect(goto).toHaveBeenCalledWith('/setup/more'));
    expect(server.calls(`PUT ${path}`)).toHaveLength(1);
  });

  it('changes nothing if it can stay as it is', async () => {
    const server = fakeServer({ [`GET ${path}`]: usual, [`GET ${path}/choices`]: { photos: 0, ready: 0, measured: false, free_bytes: 1e12, choices: [] } });
    render(Look, { auth: admin, next: '/setup/more' });
    const on = screen.getByRole('button', { name: 'Go on' });
    await waitFor(() => expect(on.closest('fieldset')?.disabled).toBe(false));
    await userEvent.setup().click(on);
    await waitFor(() => expect(goto).toHaveBeenCalledWith('/setup/more'));
    expect(server.requests.filter(({ method }) => method !== 'GET')).toHaveLength(0);
  });
});

describe('what else the gallery does', () => {
  const settings = '/api/v1/admin/settings';
  const limits = { largest_file_bytes: 1, temporary_space_bytes: 2, rescan_minutes: 15, pace: 'full' };
  const routes = {
    [`GET ${settings}/ai/search/own`]: { state: 'absent', bytes: 412e6, problem: '', photos: 4200, seconds: 5400 },
    [`GET ${settings}/faces`]: { enabled: false },
    'GET /api/v1/maps/config': { style_url: '' },
    [`GET ${settings}/importing`]: { ...limits, computer: { at_once: { full: 6, background: 1 } } },
    'GET /api/v1/config/public': config
  };
  const ready = () => waitFor(() => expect(screen.getByRole('button', { name: 'Show my photos' }).closest('fieldset')?.disabled).toBe(false));

  it('saves what somebody has changed, and names what did not work', async () => {
    const server = fakeServer({
      ...routes,
      [`POST ${settings}/ai/search/own`]: status(503),
      [`PUT ${settings}/faces`]: { enabled: true },
      [`PUT ${settings}/importing`]: ({ body }: RecordedRequest) => body
    });
    const user = userEvent.setup();
    render(More, { auth: admin });
    await ready();
    await user.click(screen.getByRole('checkbox', { name: /^Find photos by what they show/ }));
    await user.click(screen.getByRole('checkbox', { name: /^Find people/ }));
    await user.click(screen.getByRole('radio', { name: /^Only a part of it/ }));
    await user.click(screen.getByRole('button', { name: 'Show my photos' }));
    expect((await screen.findByRole('alert')).textContent).toMatch(/^This could not be saved: Find photos by what they show\./);
    expect(goto).not.toHaveBeenCalled();

    server.on(`POST ${settings}/ai/search/own`, { state: 'fetching' });
    await user.click(screen.getByRole('button', { name: 'Show my photos' }));
    await waitFor(() => expect(goto).toHaveBeenCalledWith('/'));
    const sent = (key: string) => server.calls(key).map(({ body }) => body);
    expect(sent(`PUT ${settings}/faces`)).toEqual([{ enabled: true, model: 'sface' }]);
    expect(sent(`PUT ${settings}/importing`)).toEqual([{ ...limits, pace: 'background' }]);
    expect(sent(`POST ${settings}/ai/search/own`)[1]).toEqual({ library_ids: [library.library_id] });
    // The page with the photos does not offer it again.
    expect(localStorage.getItem('steps-behind')).toBe('previews search faces');
  });

  it('lets nobody choose what it could not load, and asks again by itself', async () => {
    const server = fakeServer({ ...routes, [`GET ${settings}/faces`]: status(503), 'GET /api/v1/maps/config': status(503), [`PUT ${settings}/faces`]: { enabled: true } });
    const user = person();
    render(More, { auth: admin });
    await ready();
    const box = (name: RegExp) => screen.getByRole<HTMLInputElement>('checkbox', { name });
    expect(box(/^Find people.*your server\. This could not be loaded\. The gallery tries again by itself/).disabled).toBe(true);
    expect(box(/^Show where photos were taken.*The gallery tries again by itself/).disabled).toBe(true);
    server.on(`GET ${settings}/faces`, { enabled: false });
    await vi.advanceTimersByTimeAsync(5_100);
    await waitFor(() => expect(box(/^Find people/).disabled).toBe(false));
    expect(screen.queryByRole('checkbox', { name: /^Find people.*tries again/ })).toBeNull();
    await user.click(box(/^Find people/));
    await user.click(screen.getByRole('button', { name: 'Show my photos' }));
    await waitFor(() => expect(goto).toHaveBeenCalledWith('/'));
    expect(server.calls(`PUT ${settings}/faces`)).toHaveLength(1);
  });

  it('promises no other try for what this gallery does not have', async () => {
    fakeServer({ ...routes, [`GET ${settings}/faces`]: status(404) });
    render(More, { auth: admin });
    await ready();
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: /^Find people.*your server\. This could not be loaded\.$/ }).disabled).toBe(true);
  });

  it('does not take somebody along who has gone elsewhere meanwhile', async () => {
    const { answer, come } = later();
    fakeServer({ ...routes, [`PUT ${settings}/faces`]: () => answer });
    const user = userEvent.setup();
    const { unmount } = render(More, { auth: admin });
    await ready();
    await user.click(screen.getByRole('checkbox', { name: /^Find people/ }));
    await user.click(screen.getByRole('button', { name: 'Show my photos' }));
    unmount();
    come({ enabled: true });
    await waitFor(() => expect(localStorage.getItem('steps-behind')).toBe('previews search faces'));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(goto).not.toHaveBeenCalled();
  });

  it('goes on although the gallery cannot say how something is, and leaves that alone', async () => {
    const server = fakeServer({ ...routes, [`GET ${settings}/ai/search/own`]: { state: 'absent', bytes: 0, problem: 'not_possible', photos: 0, seconds: 0 }, [`GET ${settings}/importing`]: status(503) });
    render(More, { auth: admin });
    await ready();
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: /This model does not run on this computer/ }).disabled).toBe(true);
    expect(screen.queryByRole('radio')).toBeNull();
    await userEvent.setup().click(screen.getByRole('button', { name: 'Show my photos' }));
    await waitFor(() => expect(goto).toHaveBeenCalledWith('/'));
    expect(server.requests.filter(({ method }) => method !== 'GET')).toHaveLength(0);
  });
});

describe('the way through the steps', () => {
  const open = (path: string) => {
    window.history.replaceState({}, '', path);
    onTestFinished(() => window.history.replaceState({}, '', '/'));
    render(Layout, { children: createRawSnippet(() => ({ render: () => '<p>A step</p>' })) });
  };

  it('leads people to the only step that is theirs', async () => {
    session.signedIn(signedIn({ user: { system_role: 'user' } }));
    open('/setup/more');
    await waitFor(() => expect(goto).toHaveBeenCalledWith('/setup', { replaceState: true }));
  });

  it('has all of them for whoever runs the gallery', async () => {
    open('/setup/more');
    expect(screen.getByRole('link', { current: 'step' }).getAttribute('href')).toBe('/setup/more');
    expect(goto).not.toHaveBeenCalled();
  });
});
