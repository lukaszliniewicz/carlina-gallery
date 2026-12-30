import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, onTestFinished, vi } from 'vitest';
import PhotoFolders from './PhotoFolders.svelte';
import type { ConnectorAccount } from './auth';
import { fakeServer, status } from '../test/fake-server';
import { library, session, uuid } from '../test/fixtures';

const now = '2026-08-04T12:00:00Z';
const source = {
  id: uuid(400),
  source_binding_id: uuid(400),
  kind: 'local_readonly',
  library_id: library.library_id,
  library_key: library.library_key,
  library_name: library.library_name,
  state: 'active',
  status: { checked_at: now, photos: 12400, waiting: 0, failed: 0 },
  yours: true,
  revision: 1,
  authority_revision: 1,
  created_at: now,
  updated_at: now,
  root_reference: 'family',
  root_label: 'Family archive',
  root_path: '/Holidays'
};
const account: ConnectorAccount = {
  id: uuid(300),
  provider: 'nextcloud',
  server_url: 'https://cloud.example.com',
  login_name: 'ada',
  display_name: 'Ada',
  verified_at: now
} as ConnectorAccount;

const show = (role: 'admin' | 'user' = 'user', nextcloudEnabled = false) =>
  render(PhotoFolders, { auth: session({ user: { system_role: role } }), nextcloudEnabled });

describe('folders with photos', () => {
  it('asks those who only add photos what AI services may have of their own folders', async () => {
    const mine = { ...source, kind: 'nextcloud_dav', connector_account_id: account.id, connector_display_name: 'Ada', root_path: '/Holidays' };
    const consents = `/api/v1/libraries/${library.library_id}/consents`;
    const asked = (allowed: boolean) => ({
      providers: [{ provider: 'far', name: 'Example', approvals: [{ source_id: mine.id, allowed, outdated: false, yours: true }] }]
    });
    const server = fakeServer({
      'GET /api/v1/sources': { sources: [{ ...mine, yours: false }] },
      [`GET ${consents}`]: asked(false), [`PUT ${consents}/far`]: asked(true)
    });
    const auth = session({ user: { system_role: 'user' }, memberships: [{ ...library, role: 'contributor' }] });
    const { unmount } = render(PhotoFolders, { auth, nextcloudEnabled: false });
    await screen.findByRole('listitem', { name: 'Holidays' });
    expect(server.calls(`GET ${consents}`)).toHaveLength(0);
    unmount();

    server.on('GET /api/v1/sources', { sources: [mine] });
    render(PhotoFolders, { auth, nextcloudEnabled: false });
    const form = within(await screen.findByRole('group', { name: 'Which photos may Example have?' }));
    expect(screen.getByRole('heading', { name: /^Your folders in/ })).toBeTruthy();
    const user = userEvent.setup();
    await user.click(await form.findByRole('checkbox', { name: /Ada, folder Holidays/ }));
    await user.click(form.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(form.getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(true));
    expect(server.calls(`PUT ${consents}/far`)[0].body).toEqual({ uploaded: false, source_ids: [mine.id] });
  });

  it('says how soon it notices what others change', async () => {
    const after = (n: number, seconds: number) => ({ ...source, id: uuid(n), root_path: `/${n}`, status: { ...source.status, changes_after_seconds: seconds } });
    fakeServer({ 'GET /api/v1/sources': { sources: [after(400, 0), after(401, 10), after(402, 900)] } });
    show();
    const card = async (n: number) => (await screen.findByRole('listitem', { name: String(n) })).textContent;
    expect(await card(400)).toContain('Changes appear within seconds.');
    expect(await card(401)).toContain('The gallery looks for changes every 10 seconds.');
    expect(await card(402)).toContain('every 15 minutes.');
  });

  it('says what is there, what is on the way and what is left out', async () => {
    fakeServer({
      'GET /api/v1/sources': {
        sources: [
          {
            ...source,
            status: {
              checking: { folders_left: 1240 }, photos: 12400, waiting: 350, failed: 0,
              skipped: [{ reason: 'unsupported', count: 5012, examples: ['Holidays/film.mov', 'notes.txt'] }, { reason: 'empty', count: 1, examples: ['a.jpg'] }]
            }
          },
          { ...source, id: uuid(402), root_path: '/', status: { ...source.status, unavailable: { since: '2024-03-02T09:00:00Z', reason: 'folder_empty' } } },
          { ...source, id: uuid(403), root_path: '/Garden', status: { ...source.status, paused: true } }
        ]
      }
    });
    show();
    const holidays = within(await screen.findByRole('listitem', { name: 'Holidays' }));
    expect(holidays.getByText('This server, Family archive')).toBeTruthy();
    expect(holidays.getByText('12,400 photos')).toBeTruthy();
    expect(holidays.getByText('350 on the way')).toBeTruthy();
    expect(holidays.getByText('Looking for new photos, 1,240 folders to go')).toBeTruthy();
    expect(holidays.getByText(/^5,012 files that are no photos/).textContent).toContain('For example Holidays/film.mov, notes.txt');
    expect(holidays.getByText(/^One empty file/).textContent).toBe('One empty file a.jpg');
    expect(holidays.getByRole<HTMLButtonElement>('button', { name: 'Look now' }).disabled).toBe(true);

    const all = within(screen.getByRole('listitem', { name: 'Family archive' }));
    expect(all.getByText(/^Not available since 2 March 2024 at/)).toBeTruthy();
    expect(all.getByText(/a drive is not connected\. The photos that are already here stay visible\./)).toBeTruthy();

    const garden = within(screen.getByRole('listitem', { name: 'Garden' }));
    expect(garden.getByText(/^The account of the person who added this folder is switched off\. The photos/)).toBeTruthy();
    expect(garden.queryByRole('button', { name: 'Look now' })).toBeNull();
  });

  it('names the photos that failed and tries them again', async () => {
    const failing = { ...source, status: { ...source.status, failed: 2 } };
    const server = fakeServer({
      'GET /api/v1/sources': { sources: [failing, { ...failing, id: uuid(403), root_path: '/Other', yours: false }] },
      [`GET /api/v1/sources/${source.id}/failed`]: {
        failed: [
          { id: uuid(1), name: 'a.jpg', path: 'summer/a.jpg', reason: 'broken', failed_at: now },
          { id: uuid(2), name: 'b.jpg', path: 'b.jpg', reason: 'something new', failed_at: now }
        ]
      },
      [`POST /api/v1/sources/${source.id}/retry`]: () => status(204)
    });
    const person = userEvent.setup();
    show();
    const mine = within(await screen.findByRole('listitem', { name: 'Holidays' }));
    // Somebody else's folder only says how many there are.
    expect(within(screen.getByRole('listitem', { name: 'Other' })).queryByRole('button', { name: /could not be read/ })).toBeNull();
    await person.click(mine.getByRole('button', { name: '2 could not be read' }));
    expect((await mine.findByText('summer/a.jpg')).parentElement?.textContent).toBe('summer/a.jpg The file is damaged, or of an unusual kind.');
    expect(mine.getByText('b.jpg').parentElement?.textContent).toBe('b.jpg The file could not be read.');

    server.on('GET /api/v1/sources', { sources: [{ ...source, status: { ...source.status, waiting: 2 } }] });
    await person.click(mine.getByRole('button', { name: 'Try them all again' }));
    expect(await mine.findByText('2 on the way')).toBeTruthy();
    expect(mine.queryByText('summer/a.jpg')).toBeNull();
    expect(server.calls(`POST /api/v1/sources/${source.id}/retry`)[0].headers.get('X-CSRF-Token')).toBe('test-csrf-token');
  });

  it('adds a folder from Nextcloud or from the server', async () => {
    const inNextcloud: Record<string, unknown> = {
      '/Photos': status(404),
      '/': { path: '/', directories: [{ name: 'Pictures', path: '/Pictures' }], next_cursor: 'more' },
      '/Pictures': { path: '/Pictures', directories: [{ name: 'Summer', path: '/Pictures/Summer' }] }
    };
    const server = fakeServer({
      'GET /api/v1/sources': { sources: [] },
      'GET /api/v1/sources/local-roots': { roots: [{ id: 'family', label: 'Family archive' }] },
      'GET /api/v1/connectors': { connectors: [account] },
      [`POST /api/v1/connectors/nextcloud/${account.id}/directories`]: ({ body }: { body: unknown }) => {
        const from = body as { path?: string; cursor?: string };
        return from.cursor ? { path: '/', directories: [{ name: 'Scans', path: '/Scans' }] } : inNextcloud[from.path ?? ''];
      },
      'POST /api/v1/sources/local-roots/family/directories': { path: '/', directories: [] },
      'POST /api/v1/sources': ({ body }: { body: unknown }) => {
        if ((body as { kind: string }).kind === 'nextcloud_dav') return status(409, { error: { code: 'source_conflict', message: 'overlap' } });
        server.on('GET /api/v1/sources', { sources: [{ ...source, root_path: '/' }] });
        return status(201, { created: true, binding: { ...source, root_path: '/' } });
      }
    });
    const person = userEvent.setup();
    show('admin', true);
    expect(await screen.findByText('There are no folders yet.')).toBeTruthy();
    await person.click(await screen.findByRole('button', { name: 'Add a folder' }));

    // This account has no folder with the usual name, so the list starts at the top.
    const picker = within(screen.getByRole('group', { name: 'Folder' }));
    await person.click(await picker.findByRole('button', { name: 'Show more folders' }));
    expect(await picker.findByRole('button', { name: 'Scans' })).toBeTruthy();
    await person.click(picker.getByRole('button', { name: 'Pictures' }));
    expect(await picker.findByRole('button', { name: 'Summer' })).toBeTruthy();
    await person.click(screen.getByRole('button', { name: 'Add “Pictures”' }));
    expect((await screen.findByRole('alert')).textContent).toBe('This folder, or one above or below it, is already in the gallery.');

    await person.selectOptions(screen.getByLabelText('Where are the photos?'), 'This server, Family archive');
    expect(await picker.findByText('There are no other folders in it.')).toBeTruthy();
    await person.click(screen.getByRole('button', { name: 'Add all of it' }));
    expect(await screen.findByRole('listitem', { name: 'Family archive' })).toBeTruthy();
    expect(server.calls('POST /api/v1/sources').map(({ body }) => body)).toEqual([
      { kind: 'nextcloud_dav', library_id: library.library_id, connector_account_id: account.id, root_path: '/Pictures' },
      { kind: 'local_readonly', library_id: library.library_id, root_id: 'family', root_path: '/' }
    ]);
    expect(screen.queryByRole('group', { name: 'Folder' })).toBeNull();
  });

  it('shows a new folder although the list could not be loaded, and as the server describes it', async () => {
    const failing = { ...source, root_path: '/', yours: false, status: { ...source.status, failed: 2 } };
    const server = fakeServer({
      'GET /api/v1/sources': status(503, { error: { code: 'unavailable' } }),
      'GET /api/v1/sources/local-roots': { roots: [{ id: 'family', label: 'Family archive' }] },
      'POST /api/v1/sources/local-roots/family/directories': { path: '/', directories: [] },
      // Another administrator has added it before.
      'POST /api/v1/sources': { created: false, binding: failing }
    });
    const person = userEvent.setup();
    show('admin');
    expect(await screen.findByRole('alert')).toBeTruthy();
    await person.click(await screen.findByRole('button', { name: 'Add a folder' }));
    await person.click(await screen.findByRole('button', { name: 'Add all of it' }));
    const added = within(await screen.findByRole('listitem', { name: 'Family archive' }));
    expect(screen.queryByRole('alert')).toBeNull();
    expect(added.queryByRole('button', { name: /could not be read/ })).toBeNull();
    expect(server.calls('GET /api/v1/sources').length).toBeGreaterThan(1);
  });

  it('stays with the place that somebody has begun with', async () => {
    let answer = (_: unknown) => {};
    const server = fakeServer({
      'GET /api/v1/sources': { sources: [] },
      'GET /api/v1/sources/local-roots': { roots: [{ id: 'family', label: 'Family archive' }] },
      'GET /api/v1/connectors': () => new Promise((resolve) => { answer = resolve; }),
      'POST /api/v1/sources/local-roots/family/directories': { path: '/', directories: [] },
      'POST /api/v1/sources': { created: true, binding: { ...source, root_path: '/' } }
    });
    const person = userEvent.setup();
    show('admin', true);
    await person.click(await screen.findByRole('button', { name: 'Add a folder' }));
    const add = await screen.findByRole('button', { name: 'Add all of it' });
    answer({ connectors: [account] });
    expect((await screen.findByLabelText<HTMLSelectElement>('Where are the photos?')).selectedOptions[0].textContent).toBe('This server, Family archive');
    await person.click(add);
    await waitFor(() => expect(server.calls('POST /api/v1/sources').map(({ body }) => (body as { kind: string }).kind)).toEqual(['local_readonly']));
  });

  it('asks again only after the newest answer', async () => {
    const answers: ((photos: number) => void)[] = [];
    fakeServer({
      'GET /api/v1/sources': () => new Promise((resolve) => {
        answers.push((photos) => resolve({ sources: [{ ...source, status: { ...source.status, photos } }] }));
      }),
      [`POST /api/v1/sources/${source.id}/scan`]: () => status(202)
    });
    const person = userEvent.setup();
    show();
    answers[0](1);
    const look = await screen.findByRole('button', { name: 'Look now' });
    await person.click(look);
    await waitFor(() => expect(answers).toHaveLength(2));
    await person.click(look);
    await waitFor(() => expect(answers).toHaveLength(3));
    vi.useFakeTimers();
    onTestFinished(() => void vi.useRealTimers());
    answers[1](2);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(answers).toHaveLength(3);
    expect(screen.queryByText('2 photos')).toBeNull();
    answers[2](3);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(screen.getByText('3 photos')).toBeTruthy();
    expect(answers).toHaveLength(4);
  });

  it('leaves folders out before anything of a new folder is read', async () => {
    const folders: Record<string, unknown> = {
      '/Photos': { path: '/Photos', directories: [{ name: 'Camera', path: '/Photos/Camera' }, { name: 'Summer', path: '/Photos/Summer' }] },
      '/Photos/Summer': { path: '/Photos/Summer', directories: [] }
    };
    const server = fakeServer({
      'GET /api/v1/sources': { sources: [] },
      'GET /api/v1/connectors': { connectors: [account] },
      [`POST /api/v1/connectors/nextcloud/${account.id}/directories`]: ({ body }: { body: unknown }) => folders[(body as { path: string }).path],
      'POST /api/v1/sources': status(201, { created: true, grant: { ...source, kind: 'nextcloud_dav', connector_account_id: account.id, root_path: '/Photos' } })
    });
    const person = userEvent.setup();
    show('user', true);
    await person.click(await screen.findByRole('button', { name: 'Add a folder' }));
    const picker = () => within(screen.getByRole('group', { name: 'Folder' }));
    await picker().findByRole('button', { name: 'Camera' });
    await person.click(screen.getByRole('button', { name: 'Leave folders out' }));

    const all = await screen.findByRole<HTMLInputElement>('checkbox', { name: 'Photos' });
    expect(document.activeElement).toBe(all);
    expect((await screen.findByRole<HTMLInputElement>('checkbox', { name: 'Camera' })).checked).toBe(true);
    // Without any folder there is nothing to add.
    await person.click(all);
    const add = screen.getByRole<HTMLButtonElement>('button', { name: 'Add what is ticked' });
    expect(add.disabled).toBe(true);
    await person.click(all);

    // The ticks belong to the folder. Another one starts with all of its own.
    await person.click(screen.getByRole('checkbox', { name: 'Summer' }));
    await person.click(screen.getByRole('button', { name: 'Choose another folder' }));
    expect(screen.getByRole('group', { name: 'Folder' }).contains(document.activeElement)).toBe(true);
    await person.click(await picker().findByRole('button', { name: 'Summer' }));
    await person.click(await picker().findByRole('button', { name: 'Photos' }));
    await picker().findByRole('button', { name: 'Camera' });
    await person.click(screen.getByRole('button', { name: 'Leave folders out' }));
    expect((await screen.findByRole<HTMLInputElement>('checkbox', { name: 'Summer' })).checked).toBe(true);

    await person.click(screen.getByRole('checkbox', { name: 'Camera' }));
    await person.click(add);
    await waitFor(() => expect(server.calls('POST /api/v1/sources').map(({ body }) => body)).toEqual([
      {
        kind: 'nextcloud_dav', library_id: library.library_id, connector_account_id: account.id, root_path: '/Photos',
        selection: { name: 'Folders', default_action: 'include', case_mode: 'sensitive', rules: [{ action: 'exclude', matcher: 'prefix', pattern: '/Camera' }] }
      }
    ]));
  });

  it('removes a folder only after a question', async () => {
    const server = fakeServer({
      'GET /api/v1/sources': { sources: [source] },
      'GET /api/v1/sources/local-roots': { roots: [] },
      [`DELETE /api/v1/sources/${source.id}`]: () => {
        server.on('GET /api/v1/sources', { sources: [] });
        return status(204);
      }
    });
    HTMLDialogElement.prototype.showModal = function () { this.open = true; };
    const person = userEvent.setup();
    show('admin');
    const remove = await screen.findByRole('button', { name: 'Remove' });
    await person.click(remove);
    const question = await screen.findByRole('dialog', { name: 'Remove Holidays from My photos?' });
    expect(question.textContent).toContain('The files stay as they are.');
    expect(server.calls(`DELETE /api/v1/sources/${source.id}`)).toHaveLength(0);
    await person.click(within(question).getByRole('button', { name: 'Remove' }));
    await waitFor(() => expect(screen.queryByRole('listitem', { name: 'Holidays' })).toBeNull());
  });
});

describe('what the gallery may do in a folder', () => {
  const open = async (server: ReturnType<typeof fakeServer>, role: 'admin' | 'user' = 'admin') => {
    const user = userEvent.setup();
    show(role);
    const card = within(await screen.findByRole('listitem', { name: 'Holidays' }));
    if (role === 'admin') await user.click(card.getByText('What the gallery may do here'));
    return { user, card, server };
  };

  it('is only to look, until an administrator has read what a change means', async () => {
    const { user, card, server } = await open(fakeServer({ 'GET /api/v1/sources': { sources: [{ ...source, also_in: ['Family', 'Work'] }] }, 'GET /api/v1/sources/local-roots': { roots: [] }, [`PATCH /api/v1/sources/${source.id}`]: { ...source, may_change: true } }));
    const [look, change] = card.getAllByRole<HTMLInputElement>('radio');
    expect([look.checked, change.checked]).toEqual([true, false]);
    await user.click(change);
    const question = within(await screen.findByRole('dialog', { name: 'Let the gallery change files in “Holidays”?' }));
    expect(question.getByText(/hidden folder in it, named “.carlina-trash”/)).toBeTruthy();
    expect(question.getByText(/^This folder is also shown in Family and Work\./)).toBeTruthy();
    expect(question.getByText(/^Then Nextcloud only sees changes after it has scanned the folder, or if you say/)).toBeTruthy();
    expect(change.checked).toBe(false);
    expect(server.calls(`PATCH /api/v1/sources/${source.id}`)).toHaveLength(0);

    server.on('GET /api/v1/sources', { sources: [{ ...source, may_change: true }] });
    await user.click(question.getByRole('button', { name: 'Let it change files' }));
    expect(await card.findByText('The gallery may change files in this folder now.')).toBeTruthy();
    expect(server.calls(`PATCH /api/v1/sources/${source.id}`)[0].body).toEqual({ may_change: true });
    await waitFor(() => expect(change.checked).toBe(true));

    server.on(`PATCH /api/v1/sources/${source.id}`, { ...source, may_change: false });
    server.on('GET /api/v1/sources', { sources: [source] });
    await user.click(look);
    expect(await card.findByText(/^The gallery only looks now\./)).toBeTruthy();
    await waitFor(() => expect(look.checked).toBe(true));
  });

  it('tells Nextcloud of changes once somebody has shown it the folder there', async () => {
    const mine = { ...source, may_change: true };
    const put = `PUT /api/v1/sources/${source.id}/nextcloud-folder`;
    const server = fakeServer({
      'GET /api/v1/sources': { sources: [mine] },
      'GET /api/v1/sources/local-roots': { roots: [] },
      'GET /api/v1/connectors': { connectors: [account] },
      [`POST /api/v1/connectors/nextcloud/${account.id}/directories`]: ({ body }: { body: { path: string } }) =>
        ({ path: body.path, directories: body.path === '/' ? [{ name: 'Photos', path: '/Photos' }] : [] }),
      [put]: status(409, { error: { code: 'not_the_same', message: '' } })
    });
    const user = userEvent.setup();
    show('admin', true);
    const card = within(await screen.findByRole('listitem', { name: 'Holidays' }));
    await user.click(card.getByText('What the gallery may do here'));
    await user.click(await card.findByRole('button', { name: 'Choose it in Nextcloud' }));
    const question = within(await screen.findByRole('dialog', { name: 'Which folder in Nextcloud is “Holidays”?' }));
    await user.click(await question.findByRole('button', { name: /Photos/ }));
    await user.click(await question.findByRole('button', { name: 'Take “Photos”' }));
    expect((await question.findByRole('alert')).textContent).toContain('This is another folder.');

    const told = { ...mine, nextcloud_folder: { connector_account_id: account.id, account: 'Ada', path: '/Photos' } };
    server.on(put, told);
    server.on('GET /api/v1/sources', { sources: [told] });
    await user.click(question.getByRole('button', { name: 'Take “Photos”' }));
    expect(await card.findByText('Nextcloud, Ada, Photos')).toBeTruthy();
    expect(card.getByText('Nextcloud hears of the next change.')).toBeTruthy();
    expect(server.calls(put).at(-1)?.body).toEqual({ connector_account_id: account.id, path: '/Photos' });
    expect(screen.queryByRole('dialog')).toBeNull();

    server.on(`DELETE /api/v1/sources/${source.id}/nextcloud-folder`, status(204));
    server.on('GET /api/v1/sources', { sources: [mine] });
    await user.click(card.getByRole('button', { name: 'Stop telling Nextcloud' }));
    expect(await card.findByRole('button', { name: 'Choose it in Nextcloud' })).toBeTruthy();
  });

  it('says why Nextcloud has not heard of a change', async () => {
    const nextcloud_folder = { connector_account_id: uuid(301), account: 'Ben', path: '/', problem: 'old_names_stay' };
    const { card } = await open(fakeServer({ 'GET /api/v1/sources': { sources: [{ ...source, may_change: true, nextcloud_folder }] }, 'GET /api/v1/sources/local-roots': { roots: [] } }));
    expect(card.getByText('Nextcloud, Ben, All files')).toBeTruthy();
    expect(card.getByText(/still shows files that are gone/)).toBeTruthy();
  });

  it('stays as it is if the folder does not allow it, and says why', async () => {
    const refusal = status(409, { error: { code: 'folder_read_only', message: 'mounted that way' } });
    const { user, card } = await open(fakeServer({ 'GET /api/v1/sources': { sources: [source] }, 'GET /api/v1/sources/local-roots': { roots: [] }, [`PATCH /api/v1/sources/${source.id}`]: refusal }));
    const [look, change] = card.getAllByRole<HTMLInputElement>('radio');
    await user.click(change);
    await user.click(await screen.findByRole('button', { name: 'Let it change files' }));
    expect((await card.findByRole('alert')).textContent).toContain('Take away the “:ro” behind it');
    expect([look.checked, change.checked]).toEqual([true, false]);
  });

  it('is for administrators to decide', async () => {
    const { card } = await open(fakeServer({ 'GET /api/v1/sources': { sources: [source] } }), 'user');
    expect(card.queryByText('What the gallery may do here')).toBeNull();
  });

  it('is for Nextcloud to say in its folders', async () => {
    const mine = { ...source, kind: 'nextcloud_dav', connector_account_id: account.id, connector_display_name: 'Ada', root_path: '/Holidays' };
    fakeServer({ 'GET /api/v1/sources': { sources: [mine] }, 'GET /api/v1/connectors': { connectors: [account] } });
    show('user', true);
    const card = within(await screen.findByRole('listitem', { name: 'Holidays' }));
    await userEvent.click(await card.findByText('What the gallery may do here'));
    expect(card.getByText(/^It does what you ask it to do, as far as Nextcloud lets you/)).toBeTruthy();
    expect(card.queryByRole('radio')).toBeNull();
  });

  describe('with a folder from Nextcloud that is on the disk as well', () => {
    const mine = { ...source, kind: 'nextcloud_dav', connector_account_id: account.id, connector_display_name: 'Ada', root_path: '/Holidays' };
    const copy = { root_label: 'Nextcloud data', path: '/Pictures' };
    const put = `PUT /api/v1/sources/${source.id}/disk-copy`;
    const post = `POST /api/v1/sources/${source.id}/change-over`;

    async function compare(folder: object = mine) {
      const server = fakeServer({
        'GET /api/v1/sources': { sources: [folder] },
        'GET /api/v1/sources/local-roots': { roots: [{ id: 'other', label: 'Scans' }, { id: 'cloud', label: 'Nextcloud data' }] },
        'GET /api/v1/connectors': { connectors: [account] },
        'POST /api/v1/sources/local-roots/other/directories': { path: '/', directories: [] },
        'POST /api/v1/sources/local-roots/cloud/directories': ({ body }: { body: { path: string } }) =>
          ({ path: body.path, directories: body.path === '/' ? [{ name: 'Pictures', path: '/Pictures' }] : [] }),
        [put]: { looked_at: 100, same: 98, missing: 1, different: 1 }
      });
      const user = userEvent.setup();
      show('admin', true);
      const card = within(await screen.findByRole('listitem', { name: 'Holidays' }));
      await user.click(await card.findByText('What the gallery may do here'));
      await user.click(await card.findByRole('button', { name: 'Read it from the disk' }));
      const question = within(await screen.findByRole('dialog', { name: 'Where on this server is “Holidays”?' }));
      await user.selectOptions(question.getByLabelText('Place'), 'Nextcloud data');
      await user.click(await question.findByRole('button', { name: /Pictures/ }));
      await user.click(await question.findByRole('button', { name: 'Compare with “Pictures”' }));
      expect((await question.findByRole('alert')).textContent).toContain('This is another folder');

      expect(question.getByRole('button', { name: /All folders/ })).toBeTruthy();

      server.on(put, { looked_at: 1000, same: 995, missing: 4, different: 1 });
      await user.click(question.getByRole('button', { name: 'Compare with “Pictures”' }));
      const sure = within(await screen.findByRole('dialog', { name: 'Read “Holidays” from the disk?' }));
      expect(sure.getByText(/compared 1,000 files\. 5 are missing or different/)).toBeTruthy();
      expect(sure.queryByRole('alert')).toBeNull();
      expect(server.calls(put).at(-1)?.body).toEqual({ root_id: 'cloud', path: '/Pictures', only_look: true });
      return { user, server, card, sure };
    }

    it('reads it there and goes on changing it through Nextcloud, until somebody takes that back', async () => {
      const { user, server, card, sure } = await compare();
      expect(sure.getByRole<HTMLInputElement>('radio', { name: /^Through Nextcloud/ }).checked).toBe(true);
      expect(sure.queryByText(/^You cannot switch back/)).toBeNull();
      server.on(put, { ...mine, disk_copy: copy });
      server.on('GET /api/v1/sources', { sources: [{ ...mine, disk_copy: copy }] });
      await user.click(sure.getByRole('button', { name: 'Read from the disk' }));
      expect(await card.findByText(/^It finds the files in “Nextcloud data\/Pictures” on this server/)).toBeTruthy();
      expect(server.calls(put).at(-1)?.body).toEqual({ root_id: 'cloud', path: '/Pictures' });
      expect(server.calls(post)).toHaveLength(0);
      expect(screen.queryByRole('dialog')).toBeNull();

      server.on(`DELETE /api/v1/sources/${source.id}/disk-copy`, mine);
      server.on('GET /api/v1/sources', { sources: [mine] });
      await user.click(card.getByRole('button', { name: 'Fetch photos from Nextcloud again' }));
      expect(await card.findByRole('button', { name: 'Read it from the disk' })).toBeTruthy();
    });

    it('can stop that also when no folder of the server is left to choose from', async () => {
      const server = fakeServer({
        'GET /api/v1/sources': { sources: [{ ...mine, connector_account_id: 'of-ben', connector_display_name: 'Ben', yours: false, disk_copy: copy }] },
        'GET /api/v1/sources/local-roots': { roots: [] },
        'GET /api/v1/connectors': { connectors: [account] },
        [`DELETE /api/v1/sources/${source.id}/disk-copy`]: mine
      });
      show('admin', true);
      const card = within(await screen.findByRole('listitem', { name: 'Holidays' }));
      await userEvent.click(await card.findByText('What the gallery may do here'));
      await userEvent.click(await card.findByRole('button', { name: 'Fetch photos from Nextcloud again' }));
      await waitFor(() => expect(server.calls(`DELETE /api/v1/sources/${source.id}/disk-copy`)).toHaveLength(1));
    });

    it('can also change it there, and says before that there is no way back', async () => {
      const { user, server, card, sure } = await compare();
      await user.click(sure.getByRole('radio', { name: /^On the disk/ }));
      expect(sure.getByText(/^You cannot switch back/)).toBeTruthy();
      server.on(post, source);
      server.on('GET /api/v1/sources', { sources: [source] });
      await user.click(sure.getByRole('button', { name: 'Read from the disk' }));
      expect(await card.findByText('The gallery reads this folder from the disk now.')).toBeTruthy();
      expect(server.calls(post).at(-1)?.body).toEqual({ root_id: 'cloud', path: '/Pictures' });
      expect(screen.queryByRole('dialog')).toBeNull();
      expect(card.getAllByRole<HTMLInputElement>('radio')[0].checked).toBe(true);
    });

    it('only reads it there if it is in the Nextcloud of somebody else', async () => {
      const { sure } = await compare({ ...mine, connector_account_id: 'of-ben', connector_display_name: 'Ben', yours: false });
      expect(sure.queryByRole('radio')).toBeNull();
      expect(sure.getByText(/^Nextcloud notices each change/)).toBeTruthy();
    });
  });

  it('offers the disk only to administrators whose server has folders to choose from', async () => {
    const mine = { ...source, kind: 'nextcloud_dav', connector_account_id: account.id, connector_display_name: 'Ada', root_path: '/Holidays' };
    fakeServer({ 'GET /api/v1/sources': { sources: [mine] }, 'GET /api/v1/sources/local-roots': { roots: [] }, 'GET /api/v1/connectors': { connectors: [account] } });
    show('admin', true);
    const card = within(await screen.findByRole('listitem', { name: 'Holidays' }));
    await userEvent.click(await card.findByText('What the gallery may do here'));
    expect(card.queryByRole('button', { name: 'Read it from the disk' })).toBeNull();
  });

  it('do not say for ever that one is tried again', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    onTestFinished(() => void vi.useRealTimers());
    fakeServer({
      'GET /api/v1/sources': { sources: [{ ...source, status: { ...source.status, unavailable: { since: now, reason: 'folder_empty' } } }] },
      'GET /api/v1/sources/local-roots': { roots: [] },
      [`POST /api/v1/sources/${source.id}/scan`]: {}
    });
    show('admin');
    await userEvent.setup({ advanceTimers: vi.advanceTimersByTime }).click(await screen.findByRole('button', { name: 'Look now' }));
    expect(await screen.findByText(/The gallery tries it again now/)).toBeTruthy();
    await vi.advanceTimersByTimeAsync(31_000);
    expect(screen.queryByText(/The gallery tries it again now/)).toBeNull();
  });
});
