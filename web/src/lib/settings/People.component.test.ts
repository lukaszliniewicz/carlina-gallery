import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { library, session, user as person } from '../../test/fixtures';
import { session as current } from '../session.svelte';
import People from './People.svelte';

const bea = person(11, 'Bea');
const cyril = person(12, 'Cyril');
const members = `/api/v1/admin/libraries/${library.library_id}/members`;

function show(routes: Record<string, unknown> = {}) {
  const server = fakeServer({
    'GET /api/v1/admin/users': { users: [cyril, person(13, 'Dora', { state: 'disabled' }), session().user, bea] },
    'GET /api/v1/admin/libraries': {
      libraries: [{
        library_id: library.library_id, library_key: library.library_key, name: library.library_name,
        members: [{ user_id: bea.id, username: 'bea', display_name: 'Bea', user_state: 'active', role: 'viewer', location_precision: 'coarse', revision: 1 }]
      }]
    },
    [`PUT ${members}/${bea.id}`]: library,
    [`PUT ${members}/${cyril.id}`]: library,
    [`DELETE ${members}/${bea.id}`]: status(204),
    ...routes
  });
  current.signedIn(session());
  render(People, { auth: session() });
  return { server, user: userEvent.setup() };
}

const entry = async (name: string) => within(await screen.findByRole('listitem', { name }));

describe('people', () => {
  it('shows who is there, with switched off accounts last', async () => {
    show();
    await entry('Bea');
    expect(screen.getAllByRole('heading', { level: 2 }).map((heading) => heading.textContent)).toEqual(['Ada', 'Bea', 'Cyril', 'Dora']);
    expect((await entry('Ada')).getByText('ada, administrator, this is you')).toBeTruthy();
    expect((await entry('Dora')).queryByRole('combobox')).toBeNull();
    expect((await entry('Ada')).queryByRole('button', { name: 'Switch off this account' })).toBeNull();
  });

  it('gives access with one choice, and keeps what a person may see of places', async () => {
    const { server, user } = show();
    await user.selectOptions((await entry('Cyril')).getByLabelText('Access to My photos'), 'May add photos');
    await waitFor(() => expect(server.calls(`PUT ${members}/${cyril.id}`)).toHaveLength(1));
    expect(server.calls(`PUT ${members}/${cyril.id}`)[0].body).toEqual({ role: 'contributor', location_precision: 'exact' });

    await user.selectOptions((await entry('Bea')).getByLabelText('Access to My photos'), 'May manage the library');
    await waitFor(() => expect(server.calls(`PUT ${members}/${bea.id}`)).toHaveLength(1));
    expect(server.calls(`PUT ${members}/${bea.id}`)[0].body).toEqual({ role: 'manager', location_precision: 'coarse' });
  });

  it('lets an administrator say who may connect programs', async () => {
    const { server, user } = show({
      'GET /api/v1/admin/users': { users: [session().user, person(11, 'Bea', { programs: false })] },
      [`PUT /api/v1/admin/users/${bea.id}/programs`]: status(204)
    });
    expect((await entry('Ada')).queryByRole('checkbox')).toBeNull();
    await user.click((await entry('Bea')).getByRole('checkbox', { name: /May connect programs/ }));
    await waitFor(() => expect(server.calls(`PUT /api/v1/admin/users/${bea.id}/programs`).map(({ body }) => body)).toEqual([{ allowed: true }]));
  });

  it('asks before taking access away', async () => {
    const { server, user } = show();
    const access = async () => (await entry('Bea')).getByLabelText<HTMLSelectElement>('Access to My photos');
    await user.selectOptions(await access(), 'No access');
    await user.click(screen.getByRole('button', { name: 'Cancel' }));
    expect((await access()).value).toBe('viewer');
    expect(server.requests.filter(({ method }) => method === 'DELETE')).toEqual([]);

    await user.selectOptions(await access(), 'No access');
    await user.click(screen.getByRole('button', { name: 'Take access away' }));
    await waitFor(() => expect(server.calls(`DELETE ${members}/${bea.id}`)).toHaveLength(1));
  });

  it('shows the true access again when a change is refused', async () => {
    const { user } = show({ [`PUT ${members}/${bea.id}`]: status(409, { error: { code: 'identity_conflict', message: 'No.' } }) });
    const access = async () => (await entry('Bea')).getByLabelText<HTMLSelectElement>('Access to My photos');
    await user.selectOptions(await access(), 'May manage the library');
    expect((await screen.findByRole('alert')).textContent).toBe('A library needs at least one owner. Choose another owner first.');
    expect((await access()).value).toBe('viewer');
  });

  it('shows the newest answer after two changes, whatever comes last', async () => {
    const { server, user } = show();
    const directory = (precision: string) => ({ libraries: [{
      library_id: library.library_id, library_key: library.library_key, name: library.library_name,
      members: [bea, cyril].map(({ id, username, display_name }) => ({ user_id: id, username, display_name, user_state: 'active', role: 'viewer', location_precision: precision, revision: 1 }))
    }] });
    const { promise, resolve } = Promise.withResolvers<unknown>();
    server.on('GET /api/v1/admin/libraries', () => promise);
    await user.selectOptions((await entry('Cyril')).getByLabelText('Access to My photos'), 'May look');
    await waitFor(() => expect(server.calls('GET /api/v1/admin/libraries')).toHaveLength(2));
    server.on('GET /api/v1/admin/libraries', directory('hidden'));
    await user.selectOptions((await entry('Bea')).getByLabelText('Places in My photos'), 'No places');
    const places = async () => (await entry('Bea')).getByLabelText<HTMLSelectElement>('Places in My photos').value;
    await waitFor(async () => expect(await places()).toBe('hidden'));
    resolve(directory('exact'));
    await new Promise((done) => setTimeout(done));
    expect(await places()).toBe('hidden');
  });

  it('adds nobody before it knows the libraries', async () => {
    const { promise, resolve } = Promise.withResolvers<unknown>();
    show({ 'GET /api/v1/admin/libraries': () => promise });
    const add = screen.getByRole<HTMLButtonElement>('button', { name: 'Add a person' });
    expect(add.disabled).toBe(true);
    resolve({ libraries: [] });
    await waitFor(() => expect(add.disabled).toBe(false));
  });

  it('adds a person who can use the library at once', async () => {
    const eve = person(14, 'Eve');
    const { server, user } = show({ 'POST /api/v1/admin/users': status(201, eve), [`PUT ${members}/${eve.id}`]: library });
    await user.click(await screen.findByRole('button', { name: 'Add a person' }));
    await user.type(screen.getByLabelText('Name'), 'Eve');
    await user.type(screen.getByLabelText('Username'), 'Eve');
    await user.type(screen.getByLabelText('First password'), 'long-test-password');
    await user.click(screen.getByRole('button', { name: 'Add a person' }));
    expect(await screen.findByText('Eve can sign in now.')).toBeTruthy();
    expect(server.calls('POST /api/v1/admin/users')[0].body).toEqual({
      username: 'eve', display_name: 'Eve', system_role: 'user', password: 'long-test-password'
    });
    expect(server.calls(`PUT ${members}/${eve.id}`)[0].body).toEqual({ role: 'contributor', location_precision: 'exact' });
  });

  it('sets a new password for somebody who has forgotten theirs', async () => {
    const address = `POST /api/v1/admin/users/${bea.id}/password`;
    const { server, user } = show({ [address]: status(204) });
    expect((await entry('Ada')).queryByRole('button', { name: 'Set a new password' })).toBeNull();
    await user.click((await entry('Bea')).getByRole('button', { name: 'Set a new password' }));
    await user.type(screen.getByLabelText('New password for Bea'), 'a new long password');
    await user.click((await entry('Bea')).getByRole('button', { name: 'Set a new password' }));
    expect(await screen.findByText('Bea has a new password.')).toBeTruthy();
    expect(server.calls(address)[0].body).toEqual({ next: 'a new long password' });
    expect(screen.queryByLabelText('New password for Bea')).toBeNull();
  });

  it('switches an account on again', async () => {
    const address = `POST /api/v1/admin/users/${person(13, 'Dora').id}/enable`;
    const { server, user } = show({ [address]: status(204) });
    await user.click((await entry('Dora')).getByRole('button', { name: 'Switch on this account' }));
    await waitFor(() => expect(server.calls(address)).toHaveLength(1));
    await waitFor(() => expect(server.calls('GET /api/v1/admin/users')).toHaveLength(2));
  });
});
