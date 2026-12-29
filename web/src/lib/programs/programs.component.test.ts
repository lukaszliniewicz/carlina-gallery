import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { monthOfPhotos } from '../../test/photos';
import { session } from '../session.svelte';
import type { Deed, Program } from './api';
import Deeds from './Deeds.svelte';
import { choiceOf, choices, instructions, offered } from './choices';
import Programs from './Programs.svelte';

const claude: Program = {
  id: 'c', name: 'Claude on my laptop', scopes: choices.look, client: 'claude-code 2.3', used: '2026-12-26T14:03:00Z', created: '2026-12-01T10:00:00Z', ends: '2099-03-01T10:00:00Z'
};
const [photo] = monthOfPhotos('2026-07', 1);
const deed = (more: Partial<Deed> = {}) => ({
  id: 'd', at: '2026-12-26T14:05:00Z', program: { id: 'c', name: 'Claude on my laptop' }, photos: 24, refused: 0, sample: [], undo: 'possible',
  about: 'photos', change: { add_to_album: 'hel' }, names: { hel: 'Hel 2026' }, ...more
}) as Deed;

let server: ReturnType<typeof fakeServer>;

beforeEach(() => {
  session.signedIn(signedIn());
  server = fakeServer({
    'GET /api/v1/account/programs': { programs: [claude] },
    'GET /api/v1/changes': { changes: [] },
    'POST /api/v1/previews/requests': { photos: [] }
  });
});

describe('choices', () => {
  it('are recognised again, also without the settings that only administrators have', () => {
    expect(choiceOf(['pictures', 'view'], true)).toBe('look');
    expect(choiceOf(['view'], true)).toBeUndefined();
    expect(choiceOf(offered(true), true)).toBe('everything');
    expect(offered(false)).not.toContain('admin');
    expect(choiceOf(offered(false), false)).toBe('everything');
  });

  it('come with what to do in each program', () => {
    const { claude, opencode, codex } = instructions('https://photos.example.org/mcp', 'cg_1');
    expect(claude.text).toBe('claude mcp add --transport http --scope user gallery https://photos.example.org/mcp --header "Authorization: Bearer cg_1"');
    expect(JSON.parse(opencode.text).mcp.servers.gallery).toMatchObject({ type: 'remote', url: 'https://photos.example.org/mcp', headers: { Authorization: 'Bearer cg_1' } });
    expect(codex.text).toContain('http_headers = { Authorization = "Bearer cg_1" }');
  });
});

describe('connected programs', () => {
  it('are connected with a name and a choice, and the key is there once', async () => {
    const user = userEvent.setup();
    server.on('POST /api/v1/account/programs', { ...claude, id: 'n', name: 'Tagger', scopes: ['describe'], used: undefined, key: 'cg_secret' });
    render(Programs);
    await user.click(await screen.findByRole('button', { name: 'Connect a program' }));
    await user.type(screen.getByRole('textbox', { name: 'Name' }), 'Tagger');
    await user.click(screen.getByRole('radio', { name: /^Describe photos/ }));
    await user.selectOptions(screen.getByRole('combobox', { name: 'For how long?' }), 'One year');
    await user.click(screen.getByRole('button', { name: 'Connect' }));

    expect(await screen.findByText(/claude mcp add .*cg_secret/)).toBeTruthy();
    expect(server.calls('POST /api/v1/account/programs')[0].body).toEqual({ name: 'Tagger', scopes: ['describe'], days: 365 });
    await user.selectOptions(screen.getByRole('combobox', { name: 'Which program is it?' }), 'Another program');
    expect(screen.getByText('cg_secret')).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Done' }));
    expect(screen.queryByText(/cg_secret/)).toBeNull();
  });

  it('are listed as they are now, also if an older answer comes late', async () => {
    const user = userEvent.setup();
    let answer = (_: unknown) => {};
    server.on('GET /api/v1/account/programs', () => new Promise((resolve) => (answer = resolve)));
    server.on('POST /api/v1/account/programs', { ...claude, id: 'n', name: 'Tagger', key: 'cg_secret' });
    render(Programs);
    await user.click(screen.getByRole('button', { name: 'Connect a program' }));
    await user.type(screen.getByRole('textbox', { name: 'Name' }), 'Tagger');
    server.on('GET /api/v1/account/programs', { programs: [claude, { ...claude, id: 'n', name: 'Tagger' }] });
    await user.click(screen.getByRole('button', { name: 'Connect' }));
    await user.click(await screen.findByRole('button', { name: 'Done' }));
    expect(await screen.findByText('Tagger')).toBeTruthy();
    answer({ programs: [claude] });
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.getByText('Tagger')).toBeTruthy();
  });

  it('can get exactly the rights that somebody ticks', async () => {
    const user = userEvent.setup();
    session.signedIn(signedIn({ user: { system_role: 'user' } }));
    server.on('POST /api/v1/account/programs', { ...claude, key: 'cg_secret' });
    render(Programs);
    await user.click(await screen.findByRole('button', { name: 'Connect a program' }));
    await user.type(screen.getByRole('textbox', { name: 'Name' }), 'Mine');
    await user.click(screen.getByRole('radio', { name: /^Choose yourself/ }));
    expect(screen.queryByRole('checkbox', { name: /^Change settings/ })).toBeNull();
    await user.click(screen.getByRole('checkbox', { name: 'Download the originals' }));
    await user.click(screen.getByRole('button', { name: 'Connect' }));
    await waitFor(() => expect(server.calls('POST /api/v1/account/programs')[0]?.body).toEqual({ name: 'Mine', scopes: ['view', 'pictures', 'originals'], days: 90 }));
  });

  it('say what they may do and when they were used, and go after a second click', async () => {
    const user = userEvent.setup();
    render(Programs);
    const entry = (await screen.findByText('Claude on my laptop')).closest('li')!;
    expect(entry.textContent!.replace(/\s+/g, ' ')).toMatch(/Look Last used 26 Dec 2026, 14:03 by claude-code 2\.3\. Works until 1 March 2099\./);
    server.on('DELETE /api/v1/account/programs/c', status(204));
    await user.click(within(entry).getByRole('button', { name: 'Disconnect Claude on my laptop' }));
    expect(server.calls('DELETE /api/v1/account/programs/c')).toHaveLength(0);
    server.on('GET /api/v1/account/programs', { programs: [] });
    await user.click(within(entry).getByRole('button', { name: 'Disconnect now' }));
    await waitFor(() => expect(screen.queryByText('Claude on my laptop')).toBeNull());
  });
});

describe('what programs have done', () => {
  it('is told in sentences and can be undone', async () => {
    const user = userEvent.setup();
    server.on('GET /api/v1/changes', {
      changes: [deed({ sample: [photo] }), deed({ id: 'e', about: 'setting', change: { of: 'member', what: 'deleted', name: 'Family: Ben' }, undo: 'impossible' } as Partial<Deed>),
        ...['Anna', ''].map((name) => deed({ id: `person ${name}`, about: 'person', change: { what: 'changed', name }, undo: 'done' } as Partial<Deed>))], next: 'e'
    });
    render(Programs);
    expect(await screen.findByText('24 photos added to Hel 2026')).toBeTruthy();
    expect(screen.getByText('Access “Family: Ben” taken away')).toBeTruthy();
    expect(screen.getByText('Person “Anna” changed')).toBeTruthy();
    expect(screen.getByText('Faces without a name changed')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Show earlier ones' })).toBeTruthy();

    server.on('POST /api/v1/changes/d/undo', status(409, { error: { code: 'changed_since', message: 'something newer is in the way' } }));
    await user.click(screen.getByRole('button', { name: /^Undo/ }));
    expect((await screen.findByRole('alert')).textContent).toContain('something has changed again');
    server.on('POST /api/v1/changes/d/undo', { changed: 24, unchanged: 0, refused: [], refused_total: 0, pending: false });
    await user.click(screen.getByRole('button', { name: /^Undo/ }));
    await waitFor(() => expect(screen.getAllByText('Undone')).toHaveLength(3));
    expect(screen.queryByRole('button', { name: /^Undo/ })).toBeNull();
    expect(screen.queryByRole('status')).toBeNull();
  });

  it('shows earlier ones once, however often somebody clicks', async () => {
    const user = userEvent.setup();
    server.on('GET /api/v1/changes', { changes: [deed()], next: 'd' });
    render(Deeds);
    const more = await screen.findByRole('button', { name: 'Show earlier ones' });
    let answer = (_: unknown) => {};
    server.on('GET /api/v1/changes', () => new Promise((resolve) => (answer = resolve)));
    await user.click(more);
    expect(more).toHaveProperty('disabled', true);
    await user.click(more);
    answer({ changes: [deed({ id: 'e', photos: 7 })] });
    expect(await screen.findByText('7 photos added to Hel 2026')).toBeTruthy();
    expect(server.calls('GET /api/v1/changes').map(({ query }) => query.get('before'))).toEqual([null, 'd']);
  });

  it('says when other folders only come back later', async () => {
    fakeServer({
      'GET /api/v1/changes': { changes: [deed({ about: 'setting', change: { of: 'rules', what: 'changed', name: 'Family' } } as Partial<Deed>)], next: null },
      'POST /api/v1/changes/d/undo': { changed: 0, unchanged: 0, refused: [], refused_total: 0, pending: true }
    });
    render(Deeds);
    await userEvent.click(await screen.findByRole('button', { name: /^Undo/ }));
    expect((await screen.findByRole('status')).textContent).toBe('The gallery goes through the photos first. In a few minutes, the folders are as they were before.');
    expect(screen.queryByText('Undone')).toBeNull();
    expect(screen.queryByRole('button', { name: /^Undo/ })).toBeNull();
  });

  it('says what an undo has left as it is, and keeps what can follow later', async () => {
    const user = userEvent.setup();
    server.on('GET /api/v1/changes', { changes: [deed({}), deed({ id: 'e', change: { trash: true } } as Partial<Deed>)] });
    server.on('POST /api/v1/changes/d/undo', { changed: 22, unchanged: 0, refused: ['1', '2'].map((id) => ({ id, reason: 'changed_since' })), refused_total: 2, pending: false });
    server.on('POST /api/v1/changes/e/undo', { changed: 23, unchanged: 0, refused: [{ id: '3', reason: 'busy' }], refused_total: 1, pending: true });
    render(Programs);
    const [first, second] = await screen.findAllByRole('button', { name: /^Undo/ });
    await user.click(first);
    expect(await screen.findByText('Undone')).toBeTruthy();
    expect(screen.getByRole('status').textContent).toBe('Somebody has changed 2 photos again since then, and that stays.');
    await user.click(second);
    expect(await screen.findByText(/still being moved, so 1 photo could not/)).toBeTruthy();
    expect(screen.getAllByRole('button', { name: /^Undo/ })).toHaveLength(1);
  });
});

describe('what has happened to files', () => {
  const folder = (id: string, change: object, more: object = {}) =>
    deed({ id, about: 'folder', photos: 0, change, names: undefined, program: undefined, ...more } as unknown as Partial<Deed>);

  it('is told also without a program', async () => {
    server.on('GET /api/v1/changes', { changes: [
      folder('1', { what: 'created', name: 'Evening' }), folder('2', { what: 'renamed', name: 'Hel', to: 'Hel 2026' }),
      folder('3', { what: 'moved', name: 'Hel', to: 'Older' }), folder('4', { what: 'trashed', name: 'Blurred' }, { undo: 'done' }),
      deed({ id: '5', photos: 2, change: { move: { to: 'o', number: true } }, names: { o: 'Older' } } as Partial<Deed>),
      folder('6', { what: 'moved', name: '2024', to: 'Trips', new_name: 'Last year' }),
      deed({ id: '7', photos: 1, change: { rename: { name: 'beach' } }, sample: [{ ...photo, name: 'beach.jpg' }] } as Partial<Deed>)
    ] });
    render(Deeds, { files: true });
    expect(await screen.findByText('Folder “Evening” created')).toBeTruthy();
    for (const words of ['“Hel” is now called “Hel 2026”', '“Hel” is now in “Older”', '“Blurred” is in the trash', '2 photos moved to “Older”',
      '“2024” is now in “Trips” and called “Last year”', 'The file is now called “beach.jpg”'])
      expect(screen.getByText(words)).toBeTruthy();
    expect(screen.getAllByText(/Claude on my laptop/)).toHaveLength(2);
    expect(server.calls('GET /api/v1/changes')[0].query.get('files')).toBe('true');

    server.on('POST /api/v1/changes/2/undo', status(409, { error: { code: 'name_taken', message: '' } }));
    await userEvent.click(screen.getAllByRole('button', { name: /^Undo/ })[1]);
    expect((await screen.findByRole('alert')).textContent).toBe('There is already something with this name.');
  });
});
