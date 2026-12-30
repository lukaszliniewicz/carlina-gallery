import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { library, session, user as person, uuid } from '../../test/fixtures';
import { session as current } from '../session.svelte';
import Accounts from './Accounts.svelte';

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
    'GET /api/v1/auth/session': session(),
    [`PUT ${members}/${bea.id}`]: library,
    [`PUT ${members}/${cyril.id}`]: library,
    [`DELETE ${members}/${bea.id}`]: status(204),
    ...routes
  });
  current.signedIn(session());
  render(Accounts, { auth: session() });
  return { server, user: userEvent.setup() };
}

const entry = async (name: string) => within(await screen.findByRole('listitem', { name }));

describe('accounts', () => {
  it('shows who is there, with switched off accounts last', async () => {
    show();
    await entry('Bea');
    expect(screen.getAllByRole('heading', { level: 2 }).map((heading) => heading.textContent)).toEqual(['Ada', 'Bea', 'Cyril', 'Dora', 'Libraries']);
    expect((await entry('Ada')).getByText('ada, administrator, this is you')).toBeTruthy();
    expect((await entry('Dora')).queryByRole('combobox')).toBeNull();
    expect((await entry('Ada')).queryByRole('button', { name: 'Switch off this account' })).toBeNull();
  });

  it('gives access with one choice, and keeps what a person may see of places', async () => {
    const { server, user } = show();
    await user.selectOptions((await entry('Cyril')).getByLabelText('Access to My photos'), 'May add photos');
    await waitFor(() => expect(server.calls(`PUT ${members}/${cyril.id}`)).toHaveLength(1));
    expect(server.calls(`PUT ${members}/${cyril.id}`)[0].body).toEqual({ role: 'contributor', location_precision: 'exact', revision: 0 });

    await user.selectOptions((await entry('Bea')).getByLabelText('Access to My photos'), 'May manage the library');
    await waitFor(() => expect(server.calls(`PUT ${members}/${bea.id}`)).toHaveLength(1));
    expect(server.calls(`PUT ${members}/${bea.id}`)[0].body).toEqual({ role: 'manager', location_precision: 'coarse', revision: 1 });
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

  it('shortens the name of a library when it needs a number', async () => {
    const [eve, name] = [person(14, 'Eve'), 'E'.repeat(200)];
    const { server, user } = show({
      'POST /api/v1/admin/users': status(201, eve), [`PUT ${members}/${eve.id}`]: library, 'POST /api/v1/admin/libraries': status(201, { library_id: uuid(200) }),
      'GET /api/v1/admin/libraries': { libraries: [{ library_id: library.library_id, library_key: 'photos', name, members: [] }] }
    });
    await user.click(await screen.findByRole('button', { name: 'Add a person' }));
    await user.click(screen.getByLabelText('Name'));
    await user.paste(name);
    await user.type(screen.getByLabelText('Username'), 'eve');
    await user.type(screen.getByLabelText('First password'), 'long-test-password');
    await user.click(screen.getByRole('checkbox', { name: /With a library of their own/ }));
    await user.click(screen.getByRole('button', { name: 'Add a person' }));
    await waitFor(() => expect(server.calls('POST /api/v1/admin/libraries')).toHaveLength(1));
    expect(server.calls('POST /api/v1/admin/libraries')[0].body).toMatchObject({ name: `${'E'.repeat(198)} 2` });
  });

  it('gives a new person a library that nobody else sees', async () => {
    const eve = person(14, 'Eve');
    const { server, user } = show({
      'POST /api/v1/admin/users': status(201, eve), [`PUT ${members}/${eve.id}`]: library, 'POST /api/v1/admin/libraries': status(201, { library_id: uuid(200) }),
      'GET /api/v1/admin/libraries': { libraries: [{ library_id: library.library_id, library_key: 'photos', name: 'eve', members: [] }] }
    });
    await user.click(await screen.findByRole('button', { name: 'Add a person' }));
    await user.type(screen.getByLabelText('Name'), 'Eve');
    await user.type(screen.getByLabelText('Username'), 'eve');
    await user.type(screen.getByLabelText('First password'), 'long-test-password');
    await user.click(screen.getByRole('checkbox', { name: /With a library of their own/ }));
    await user.click(screen.getByRole('button', { name: 'Add a person' }));
    expect(await screen.findByText('Eve can sign in now.')).toBeTruthy();
    expect(server.calls('POST /api/v1/admin/libraries').map(({ body }) => body)).toEqual([{ name: 'Eve 2', owner_id: eve.id, language: 'en' }]);
  });

  it('says when a new person did not get everything', async () => {
    const { user } = show({ 'POST /api/v1/admin/users': status(201, person(14, 'Eve')), [`PUT ${members}/${person(14, 'Eve').id}`]: library, 'POST /api/v1/admin/libraries': status(500) });
    await user.click(await screen.findByRole('button', { name: 'Add a person' }));
    await user.type(screen.getByLabelText('Name'), 'Eve');
    await user.type(screen.getByLabelText('Username'), 'eve');
    await user.type(screen.getByLabelText('First password'), 'long-test-password');
    await user.click(screen.getByRole('checkbox', { name: /With a library of their own/ }));
    await user.click(screen.getByRole('button', { name: 'Add a person' }));
    expect(await screen.findByText(/Eve can sign in now, but not all/)).toBeTruthy();
  });

  it('adds a library for one of several people', async () => {
    let taken = true;
    const { server, user } = show({
      'POST /api/v1/admin/libraries': () => taken ? status(409, { error: { code: 'identity_conflict', message: '' } }) : status(201, { library_id: uuid(200) })
    });
    await user.click(await screen.findByRole('button', { name: 'Add a library' }));
    await user.type(screen.getByLabelText('Name of the library'), 'Only mine');
    expect(within(screen.getByLabelText('Belongs to')).queryByRole('option', { name: 'Dora' })).toBeNull();
    await user.selectOptions(screen.getByLabelText('Belongs to'), 'Cyril');
    await user.click(screen.getByRole('button', { name: 'Add a library' }));
    expect((await screen.findByRole('alert')).textContent).toBe('Another library has this name.');
    taken = false;
    await user.click(screen.getByRole('button', { name: 'Add a library' }));
    expect(await screen.findByText('Only mine is there now.')).toBeTruthy();
    expect(server.calls('POST /api/v1/admin/libraries')[1].body).toEqual({ name: 'Only mine', owner_id: cyril.id, language: 'en' });
  });

  it('shows only the libraries that somebody has access to, and can give more', async () => {
    const other = `/api/v1/admin/libraries/${uuid(200)}/members/${bea.id}`;
    const { server, user } = show({
      'GET /api/v1/admin/libraries': { libraries: [
        { library_id: library.library_id, library_key: 'photos', name: 'My photos', members: [{ user_id: bea.id, display_name: 'Bea', role: 'viewer', location_precision: 'exact' }] },
        { library_id: uuid(200), library_key: 'other', name: 'Cyril', members: [{ user_id: cyril.id, display_name: 'Cyril', role: 'owner', location_precision: 'exact' }] }
      ] },
      [`PUT ${other}`]: library
    });
    const entryOfBea = await entry('Bea');
    expect(entryOfBea.getByLabelText('Access to My photos')).toBeTruthy();
    expect(entryOfBea.queryByLabelText('Access to Cyril')).toBeNull();
    await user.selectOptions(entryOfBea.getByLabelText('Access to another library'), 'Cyril');
    await waitFor(() => expect(server.calls(`PUT ${other}`).map(({ body }) => body)).toEqual([{ role: 'viewer', location_precision: 'exact', revision: 0 }]));
  });

  it('shows the access that somebody else has just changed', async () => {
    const own = `/api/v1/admin/libraries/${library.library_id}/members/${bea.id}`;
    const access = (role: string, revision: number) => ({ libraries: [
      { library_id: library.library_id, library_key: 'photos', name: 'My photos', members: [{ user_id: bea.id, display_name: 'Bea', role, location_precision: 'exact', revision }] }
    ] });
    const { server, user } = show({
      'GET /api/v1/admin/libraries': access('manager', 3),
      [`PUT ${own}`]: () => status(409, { error: { code: 'access_changed', message: 'x' } })
    });
    const places = (await entry('Bea')).getByLabelText('Places in My photos');
    server.on('GET /api/v1/admin/libraries', access('viewer', 4));
    await user.selectOptions(places, 'hidden');
    expect((await screen.findByRole('alert')).textContent).toContain('Somebody else has just changed this access.');
    expect(server.calls(`PUT ${own}`)[0].body).toEqual({ role: 'manager', location_precision: 'hidden', revision: 3 });
    expect((await entry('Bea')).getByLabelText<HTMLSelectElement>('Access to My photos').value).toBe('viewer');
  });

  it('does not call old access the present one', async () => {
    const own = `/api/v1/admin/libraries/${library.library_id}/members/${bea.id}`;
    const { server, user } = show({ [`PUT ${own}`]: () => status(409, { error: { code: 'access_changed', message: 'x' } }) });
    const role = (await entry('Bea')).getByLabelText('Access to My photos');
    server.on('GET /api/v1/admin/libraries', status(503));
    await user.selectOptions(role, 'manager');
    expect(await screen.findByText(/Somebody else has just changed this access\. Load the page again/)).toBeTruthy();
    expect(screen.queryByText(/This is how it is now/)).toBeNull();
  });

  it('does not call old access the present one either if somebody has asked again meanwhile', async () => {
    const own = `PUT ${members}/${bea.id}`;
    const { server, user } = show({ [own]: () => status(409, { error: { code: 'access_changed', message: 'x' } }) });
    const [first, second] = [Promise.withResolvers<unknown>(), Promise.withResolvers<unknown>()];
    const answers = [first.promise, second.promise];
    const role = async (name: string) => (await entry(name)).getByLabelText('Access to My photos');
    const [hers, his] = [await role('Bea'), await role('Cyril')];
    server.on('GET /api/v1/admin/libraries', () => answers.shift());
    await user.selectOptions(hers, 'manager');
    await waitFor(() => expect(answers).toHaveLength(1));
    await user.selectOptions(his, 'viewer');
    await waitFor(() => expect(answers).toHaveLength(0));
    first.resolve(status(503));
    second.resolve(status(503));
    expect(await screen.findByText(/Somebody else has just changed this access\. Load the page again/)).toBeTruthy();
    expect(screen.queryByText(/This is how it is now/)).toBeNull();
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
