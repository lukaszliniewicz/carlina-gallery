import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { createRawSnippet } from 'svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import Layout from '../../routes/(gallery)/people/+layout.svelte';
import { fakeServer, status, type RecordedRequest } from '../../test/fake-server';
import { config, library, session as signedIn } from '../../test/fixtures';
import { monthOfPhotos, summary } from '../../test/photos';
import type { Details } from '../photos/api';
import { session } from '../session.svelte';
import { message } from '../ui/message.svelte';
import Facts from '../viewer/Facts.svelte';
import type { Group, People } from './api';
import Check from './Check.svelte';
import { make } from './doing';
import PeoplePage from './People.svelte';
import PersonPage from './PersonPage.svelte';

const goto = vi.hoisted(() => vi.fn(() => Promise.resolve()));
vi.mock('$app/navigation', async (original) => ({ ...(await original()), goto }));

const face = (id: string) => ({ id, photo: 'p', picture: `/api/v1/faces/${id}/picture` });
const somebody = (id: string, name: string, more: Partial<Group> = {}): Group => ({
  id, name, library: library.library_id, photos: 12, unsure: 0, hidden: false, cover: face(`${id}1`), sample: ['1', '2', '3'].map((n) => face(id + n)), ...more
});
const anna = somebody('anna', 'Anna', { photos: 40, unsure: 5 });
const [one, two] = [somebody('one', '', { photos: 9 }), somebody('two', '', { photos: 7 })];
const answer = (more: Partial<People> = {}): People => ({ people: [anna], groups: [one, two], small: 0, hidden: 0, doubts: [], ...more });
const july = monthOfPhotos('2024-07', 3, 1);

let server: ReturnType<typeof fakeServer>;
const user = userEvent.setup();
const button = (name: string | RegExp) => screen.findByRole('button', { name });

beforeEach(() => {
  session.signedIn(signedIn());
  message.close();
  // The test environment does not know how to show dialogs and menus.
  HTMLDialogElement.prototype.showModal = function () { this.open = true; };
  Object.defineProperty(HTMLElement.prototype, 'clientWidth', { configurable: true, get: () => 1100 });
  server = fakeServer({
    'GET /api/v1/people': answer(),
    'GET /api/v1/people/anna': anna,
    'GET /api/v1/photos/months': { months: [summary('2024-07', july)], undated: { photos: 0, width: 0 } },
    'GET /api/v1/photos': { photos: july, next: null },
    'POST /api/v1/previews/requests': { photos: [] }
  });
  return () => delete (HTMLElement.prototype as { clientWidth?: number }).clientWidth;
});

describe('the page with all people', () => {
  it('gives names to one group after the other, without the faces of somebody else', async () => {
    server.on('PATCH /api/v1/people/one', { undo: 'first' });
    server.on('POST /api/v1/people/two/join', { undo: 'second' });
    render(PeoplePage);
    expect((await screen.findByRole('link', { name: /Anna/ })).getAttribute('href')).toBe('/people/anna');
    await user.click(await button('Name them'));
    await user.click(await button('Face 2'));
    await user.type(screen.getByLabelText('Name'), ' Jan {Enter}');
    expect(await screen.findByText('Jan has a name now.')).toBeTruthy();
    expect(server.calls('PATCH /api/v1/people/one')[0].body).toEqual({ name: 'Jan', are: ['one1', 'one3'], are_not: ['one2'] });
    // The next group begins from the start, and a name that is there already means the same person.
    await waitFor(() => expect(screen.getByLabelText<HTMLInputElement>('Name').value).toBe(''));
    await user.type(screen.getByLabelText('Name'), 'anna{Enter}');
    await waitFor(() => expect(server.calls('POST /api/v1/people/two/join')).toHaveLength(1));
    expect(server.calls('POST /api/v1/people/two/join')[0].body).toEqual({ person: 'anna', are: ['two1', 'two2', 'two3'], are_not: [] });
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('stays with a group that could not be saved', async () => {
    server.on('PATCH /api/v1/people/one', status(500));
    render(PeoplePage);
    await user.click(await button(/9 photos. Who is this/));
    await user.type(screen.getByLabelText('Name'), 'Jan{Enter}');
    expect(await screen.findByText('This did not work. Try again.')).toBeTruthy();
    expect(screen.getByLabelText<HTMLInputElement>('Name').value).toBe('Jan');
  });

  it('asks about two that could be the same, and takes an answer back', async () => {
    const other = somebody('x', '', { photos: 3 });
    server.on('GET /api/v1/people', answer({ doubts: [{ id: 'd1', one: anna, other }, { id: 'd2', one, other: two }] }));
    server.on('POST /api/v1/people/doubts/d2', { undo: 'u' });
    server.on('POST /api/v1/people/undo/u', status(409, { error: { code: 'changed_since', message: '' } }));
    render(PeoplePage);
    const question = await screen.findByRole('region', { name: 'Is this the same person?' });
    expect(within(question).getByRole('link', { name: /Anna/ })).toBeTruthy();
    await user.click(within(question).getByRole('button', { name: 'Later' }));
    expect(within(question).queryByRole('link', { name: /Anna/ })).toBeNull();
    await user.click(within(question).getByRole('button', { name: 'No' }));
    expect(await screen.findByText('They stay apart.')).toBeTruthy();
    expect(server.calls('POST /api/v1/people/doubts/d2')[0].body).toEqual({ same: false });
    expect(screen.queryByRole('region', { name: 'Is this the same person?' })).toBeNull();
    await user.click(await button('Undo'));
    expect(await screen.findByText(/cannot be undone/)).toBeTruthy();
  });

  it('puts any number of them together who are the same person', async () => {
    server.on('POST /api/v1/people/join', { undo: 'u' });
    render(PeoplePage);
    await user.click(await button('Choose'));
    const join = await button('Same person') as HTMLButtonElement;
    await user.click(await button('Choose: Without a name, 9 photos'));
    expect(join.disabled).toBe(true);
    await user.click(await button('Choose: Without a name, 7 photos'));
    await user.click(await button('Choose: Anna, 40 photos'));
    expect(screen.getByText('3 chosen')).toBeTruthy();
    await user.click(join);
    expect(await screen.findByText('All photos are together now: Anna')).toBeTruthy();
    expect(server.calls('POST /api/v1/people/join')[0].body).toEqual({ people: ['one', 'two', 'anna'], stays: 'anna' });
    expect(screen.getByRole('link', { name: /Anna/ })).toBeTruthy();
  });

  it('asks for the name of groups that are put together', async () => {
    server.on('POST /api/v1/people/join', { undo: 'u' });
    render(PeoplePage);
    const chooseBoth = async () => {
      await user.click(await button('Choose'));
      for (const photos of [9, 7]) await user.click(await button(`Choose: Without a name, ${photos} photos`));
      await user.click(await button('Same person'));
    };
    await chooseBoth();
    await user.type(screen.getByLabelText('Name'), 'Jan{Enter}');
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await chooseBoth();
    await user.type(screen.getByLabelText('Name'), 'anna{Enter}');
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await chooseBoth();
    await user.click(await button('Name later'));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(server.calls('POST /api/v1/people/join').map(({ body }) => body)).toEqual([
      { people: ['one', 'two'], name: 'Jan' }, { people: ['one', 'two', 'anna'], stays: 'anna' }, { people: ['one', 'two'] }
    ]);
    await user.click(await button('Choose'));
    await user.keyboard('{Escape}');
    expect(screen.queryByRole('button', { name: 'Same person' })).toBeNull();
  });

  it('shows why an assistant asks, and which of two names stays', async () => {
    const ania = somebody('ania', 'Ania', { photos: 3 });
    server.on('GET /api/v1/people', answer({ people: [anna, ania], doubts: [{ id: 'd1', one: anna, other: ania, reason: 'Both are at the same wedding.' }] }));
    server.on('POST /api/v1/people/join', { undo: 'u' });
    render(PeoplePage);
    expect(await screen.findByText('An assistant asks this: “Both are at the same wedding.”')).toBeTruthy();
    await user.click(await button('Yes'));
    await user.click(screen.getByRole('radio', { name: 'Ania' }));
    await user.click(await button('Same person'));
    await waitFor(() => expect(server.calls('POST /api/v1/people/join')).toHaveLength(1));
    expect(server.calls('POST /api/v1/people/join')[0].body).toEqual({ people: ['anna', 'ania'], stays: 'ania' });
  });

  it('chooses nobody for somebody who only looks', async () => {
    session.signedIn(signedIn({ memberships: [{ ...library, role: 'viewer' }] }));
    render(PeoplePage);
    await screen.findByRole('link', { name: /Anna/ });
    expect(screen.queryByRole('button', { name: 'Choose' })).toBeNull();
  });

  it('shows small groups and hidden people when somebody asks', async () => {
    server.on('GET /api/v1/people', answer({ people: [], groups: [], small: 2, hidden: 1 }));
    server.on('GET /api/v1/people/others', ({ query }: RecordedRequest) => query.get('which') === 'hidden' ? { groups: [somebody('post', 'Postman', { hidden: true })] }
      : query.get('after') ? { groups: [somebody('s2', '', { photos: 1 })] } : { groups: [somebody('s1', '', { photos: 2 })], next: 's1' });
    render(PeoplePage);
    await user.click(await button('Show 2 more, with only one or two faces'));
    expect(await button(/2 photos. Who is this/)).toBeTruthy();
    await user.click(await button('Show more'));
    expect(await button(/1 photo. Who is this/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Show more' })).toBeNull();
    expect(await button('Choose')).toBeTruthy();
    await user.click(await button('Show hidden people (1)'));
    expect(await screen.findByRole('link', { name: /Postman/ })).toBeTruthy();
  });

  it('keeps all that somebody has asked for when a name is given', async () => {
    const small = ['s1', 's2', 's3'].map((id, index) => somebody(id, '', { photos: 6 - index }));
    let left = small;
    server.on('GET /api/v1/people', answer({ groups: [], small: 3 }));
    server.on('GET /api/v1/people/others', ({ query }: RecordedRequest) => {
      const at = left.findIndex(({ id }) => id === query.get('after')) + 1;
      return { groups: left.slice(at, at + 1), ...(at + 1 < left.length && { next: left[at].id }) };
    });
    server.on('PATCH /api/v1/people/s1', () => {
      left = small.slice(1);
      return { undo: 'u' };
    });
    render(PeoplePage);
    await user.click(await button('Show 3 more, with only one or two faces'));
    for (const photos of [6, 5]) {
      await button(new RegExp(`${photos} photos. Who is this`));
      await user.click(await button('Show more'));
    }
    await user.click(await button(/6 photos. Who is this/));
    await user.type(screen.getByLabelText('Name'), 'Jan{Enter}');
    await waitFor(() => expect(screen.queryByRole('button', { name: /6 photos. Who is this/ })).toBeNull());
    for (const photos of [5, 4]) expect(await button(new RegExp(`${photos} photos. Who is this`))).toBeTruthy();
  });

  it('tries again by itself when it could not be loaded after a change', async () => {
    const other = somebody('x', '', { photos: 3 });
    server.on('GET /api/v1/people', answer({ doubts: [{ id: 'd1', one: anna, other }] }));
    server.on('POST /api/v1/people/doubts/d1', { undo: 'u' });
    render(PeoplePage);
    await screen.findByRole('region', { name: 'Is this the same person?' });
    server.on('GET /api/v1/people', status(503));
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const quick = userEvent.setup({ advanceTimers: vi.advanceTimersByTime.bind(vi) });
      await quick.click(screen.getByRole('button', { name: 'Yes' }));
      await vi.advanceTimersByTimeAsync(100);
      expect(screen.getByRole('alert').textContent).toContain('tries again');
      server.on('GET /api/v1/people', answer({ people: [{ ...anna, photos: 43 }] }));
      await vi.advanceTimersByTimeAsync(5000);
      expect(screen.getByRole('link', { name: /43 photos/ })).toBeTruthy();
      expect(screen.queryByRole('alert')).toBeNull();
      expect(server.calls('POST /api/v1/people/doubts/d1')).toHaveLength(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('is only there while the gallery looks for people', () => {
    const children = createRawSnippet(() => ({ render: () => '<p>Everybody</p>' }));
    session.config = { ...config, people: false };
    const page = render(Layout, { children });
    expect(screen.getByText('This gallery does not look for people in the photos.')).toBeTruthy();
    expect(screen.queryByText('Everybody')).toBeNull();
    page.unmount();
    session.config = { ...config, people: true };
    render(Layout, { children });
    expect(screen.getByText('Everybody')).toBeTruthy();
  });

  it('says when nobody has been found yet, and how many photos are still to be searched', async () => {
    server.on('GET /api/v1/people', answer({ people: [], groups: [], unsearched: 1200 }));
    render(PeoplePage);
    expect(await screen.findByRole('heading', { name: 'Nobody has been found yet' })).toBeTruthy();
    expect(screen.getByText(/still has to look for faces in 1,200 photos/)).toBeTruthy();
  });

  it('says nothing of a search that is complete', async () => {
    render(PeoplePage);
    expect(await screen.findByRole('link', { name: /Anna/ })).toBeTruthy();
    expect(screen.queryByText(/still has to look/)).toBeNull();
  });
});

describe('the page of a person', () => {
  it('has their photos, and takes out those with somebody else', async () => {
    server.on('POST /api/v1/people/anna/faces', { undo: 'u' });
    for (const { id } of july) server.on(`GET /api/v1/photos/${encodeURIComponent(id)}`, { may: { like: false } });
    render(PersonPage, { id: 'anna' });
    expect(await screen.findByRole('heading', { name: 'Anna' })).toBeTruthy();
    expect(JSON.parse(server.calls('GET /api/v1/photos/months')[0].query.get('selection')!)).toEqual({ person: 'anna' });
    expect(screen.getByRole('link', { name: 'Check 5 faces' }).getAttribute('href')).toBe('/people/anna/faces');
    for (const box of (await screen.findAllByRole('button', { name: /^Choose Photo/ })).slice(0, 2)) await user.click(box);
    await user.click(screen.getByText('This is not Anna'));
    await waitFor(() => expect(server.calls('POST /api/v1/people/anna/faces')).toHaveLength(1));
    expect(server.calls('POST /api/v1/people/anna/faces')[0].body).toEqual({ not_in: [july[0].id, july[1].id] });
    expect(await screen.findByText('2 photos no longer with Anna')).toBeTruthy();
  });

  it('puts two together that get the same name', async () => {
    server.on('GET /api/v1/people', answer({ people: [anna, somebody('jan', 'Jan')] }));
    server.on('POST /api/v1/people/anna/join', { undo: 'u' });
    render(PersonPage, { id: 'anna' });
    await user.click(await button('Change the name'));
    const name = screen.getByLabelText('Name');
    await user.clear(name);
    await user.type(name, 'JAN');
    await user.click(await button('Same person'));
    await waitFor(() => expect(server.calls('POST /api/v1/people/anna/join')).toHaveLength(1));
    expect(server.calls('POST /api/v1/people/anna/join')[0].body).toEqual({ person: 'jan' });
  });

  it('finds more of the same person', async () => {
    server.on('GET /api/v1/people/anna/alike', { people: [{ ...one, first: '2009-01-01', last: '2014-05-06', places: ['Gdańsk'] }, two] });
    server.on('POST /api/v1/people/join', { undo: 'u' });
    render(PersonPage, { id: 'anna' });
    await user.click(await button('Find more of Anna'));
    const dialog = within(await screen.findByRole('dialog', { name: 'Who of them is also Anna?' }));
    await user.click(await dialog.findByRole('button', { name: 'Without a name, 9 photos, 2009–2014, Gdańsk' }));
    await user.click(dialog.getByRole('button', { name: 'Same person' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(server.calls('POST /api/v1/people/join')[0].body).toEqual({ people: ['anna', 'one'], stays: 'anna' });
  });

  it('joins only those who are still ticked after the list has been loaded again', async () => {
    server.on('GET /api/v1/people/anna/alike', { people: [one, two] });
    server.on('POST /api/v1/people/join', { undo: 'u' });
    render(PersonPage, { id: 'anna' });
    await user.click(await button('Find more of Anna'));
    const box = async (name: RegExp) => (await within(await screen.findByRole('dialog')).findByRole('button', { name })) as HTMLButtonElement;
    await user.click(await box(/9 photos/));
    await user.click(await box(/7 photos/));
    // Something else about people is taken back meanwhile, and one of them is gone.
    server.on('GET /api/v1/people/anna/alike', { people: [{ ...two }] });
    server.on('GET /api/v1/people/anna', { ...anna });
    await make(() => Promise.resolve({ undo: 'v' }), 'Something else');
    await waitFor(() => expect(screen.queryByRole('button', { name: /9 photos/ })).toBeNull());
    expect((await box(/7 photos/)).getAttribute('aria-pressed')).toBe('true');
    await user.click(await box(/^Same person/));
    await waitFor(() => expect(server.calls('POST /api/v1/people/join')).toHaveLength(1));
    expect(server.calls('POST /api/v1/people/join')[0].body).toEqual({ people: ['anna', 'two'], stays: 'anna' });
  });

  it('leaves somebody alone who has closed the window before the answer came', async () => {
    let answerNow = () => {};
    server.on('GET /api/v1/people/one', one);
    server.on('GET /api/v1/people/one/alike', { people: [anna] });
    server.on('POST /api/v1/people/join', () => new Promise((resolve) => (answerNow = () => resolve({ undo: 'u' }))));
    render(PersonPage, { id: 'one' });
    await user.click(await button('Find more of this person'));
    await user.click(await within(screen.getByRole('dialog')).findByRole('button', { name: /^Anna/ }));
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Same person' }));
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Cancel' }));
    goto.mockClear();
    answerNow();
    await waitFor(() => expect(message.text).toBe('All photos are together now: Anna'));
    expect(goto).not.toHaveBeenCalled();
  });

  it('takes a group for one person with a name at most', async () => {
    server.on('GET /api/v1/people/one', one);
    server.on('GET /api/v1/people/one/alike', { people: [anna, somebody('jan', 'Jan'), two] });
    server.on('POST /api/v1/people/join', { undo: 'u' });
    render(PersonPage, { id: 'one' });
    await user.click(await button('Find more of this person'));
    for (const name of [/^Anna/, /^Without a name, 7/, /^Jan/]) await user.click(await within(screen.getByRole('dialog')).findByRole('button', { name }));
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Same person' }));
    await waitFor(() => expect(server.calls('POST /api/v1/people/join')).toHaveLength(1));
    expect(server.calls('POST /api/v1/people/join')[0].body).toEqual({ people: ['one', 'jan', 'two'], stays: 'jan' });
  });

  it('shows the other person as before when somebody takes that back there', async () => {
    let jan = somebody('jan', 'Jan', { photos: 52 });
    server.on('GET /api/v1/people', answer({ people: [anna, jan] }));
    server.on('GET /api/v1/people/jan', () => jan);
    server.on('POST /api/v1/people/anna/join', { undo: 'u' });
    server.on('POST /api/v1/people/undo/u', () => {
      jan = { ...jan, photos: 12 };
      return status(204);
    });
    const page = render(PersonPage, { id: 'anna' });
    await user.click(await button('Change the name'));
    await user.clear(screen.getByLabelText('Name'));
    await user.type(screen.getByLabelText('Name'), 'Jan');
    await user.click(await button('Same person'));
    await waitFor(() => expect(message.text).toBe('All photos are together now: Jan'));
    page.unmount();
    render(PersonPage, { id: 'jan' });
    expect(await screen.findByText('52 photos')).toBeTruthy();
    await user.click(await button('Undo'));
    expect(await screen.findByText('12 photos')).toBeTruthy();
  });

  it('gets the new name also when it cannot be loaded at first', async () => {
    server.on('PATCH /api/v1/people/anna', { undo: 'u' });
    render(PersonPage, { id: 'anna' });
    await user.click(await button('Change the name'));
    await user.type(screen.getByLabelText('Name'), ' Maria');
    server.on('GET /api/v1/people/anna', status(503));
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const quick = userEvent.setup({ advanceTimers: vi.advanceTimersByTime.bind(vi) });
      await quick.click(screen.getByRole('button', { name: 'Save' }));
      await vi.advanceTimersByTimeAsync(100);
      expect(screen.getByRole('alert').textContent).toContain('tries again');
      server.on('GET /api/v1/people/anna', { ...anna, name: 'Anna Maria' });
      await vi.advanceTimersByTimeAsync(5000);
      expect(screen.getByRole('heading', { name: 'Anna Maria' })).toBeTruthy();
      expect(screen.queryByRole('alert')).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it('changes nothing for somebody who only looks', async () => {
    session.signedIn(signedIn({ memberships: [{ ...library, role: 'viewer' }] }));
    render(PersonPage, { id: 'anna' });
    await screen.findAllByRole('button', { name: /^Choose Photo/ });
    expect(screen.queryByRole('button', { name: 'Change the name' })).toBeNull();
    expect(screen.queryByRole('link', { name: 'Check 5 faces' })).toBeNull();
  });

  it('says that there is nobody any more', async () => {
    server.on('GET /api/v1/people/gone', status(404));
    render(PersonPage, { id: 'gone' });
    expect(await screen.findByRole('heading', { name: 'There is nobody here any more' })).toBeTruthy();
  });
});

describe('checking faces', () => {
  it('confirms what is right and takes out what is wrong in one step', async () => {
    window.scrollTo = vi.fn();
    let left = ['a', 'b', 'c'].map(face);
    server.on('GET /api/v1/people/anna/faces', () => ({ faces: left }));
    server.on('POST /api/v1/people/anna/faces', () => { left = []; return { undo: 'u' }; });
    render(Check, { id: 'anna' });
    expect(await button('All 3 are Anna')).toBeTruthy();
    await user.click(await button('Face 2'));
    await user.click(await button('1 is not Anna, 2 are'));
    expect(await screen.findByRole('heading', { name: 'All faces are checked' })).toBeTruthy();
    expect(server.calls('POST /api/v1/people/anna/faces')[0].body).toEqual({ are: ['a', 'c'], are_not: ['b'] });
  });

  it('waits for the next faces, also when they do not come at once', async () => {
    window.scrollTo = vi.fn();
    server.on('GET /api/v1/people/anna/faces', { faces: ['a', 'b'].map(face) });
    server.on('POST /api/v1/people/anna/faces', { undo: 'u' });
    render(Check, { id: 'anna' });
    await button('All 2 are Anna');
    server.on('GET /api/v1/people/anna/faces', status(503));
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const quick = userEvent.setup({ advanceTimers: vi.advanceTimersByTime.bind(vi) });
      await quick.click(screen.getByRole('button', { name: 'All 2 are Anna' }));
      await vi.advanceTimersByTimeAsync(100);
      expect(screen.getByRole('alert').textContent).toContain('tries again');
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'All 2 are Anna' }).disabled).toBe(true);
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Face 1' }).disabled).toBe(true);
      server.on('GET /api/v1/people/anna/faces', { faces: ['c'].map(face) });
      await vi.advanceTimersByTimeAsync(5000);
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'This is Anna' }).disabled).toBe(false);
      expect(server.calls('POST /api/v1/people/anna/faces')).toHaveLength(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('keeps what is chosen, and waits for the answer, while something else about people changes', async () => {
    window.scrollTo = vi.fn();
    const saved = Promise.withResolvers<unknown>();
    server.on('GET /api/v1/people/anna/faces', { faces: ['a', 'b', 'c'].map(face) });
    server.on('POST /api/v1/people/anna/faces', () => saved.promise);
    render(Check, { id: 'anna' });
    await user.click(await button('Face 2'));
    await user.click(await button('Face 3'));
    const again = async (faces: string[]) => {
      const asked = server.calls('GET /api/v1/people/anna/faces').length;
      server.on('GET /api/v1/people/anna/faces', { faces: faces.map(face) });
      await make(async () => ({ undo: 'other' }), 'Something else');
      await waitFor(() => expect(server.calls('GET /api/v1/people/anna/faces')).toHaveLength(asked + 1));
      await new Promise((resolve) => setTimeout(resolve, 20));
    };
    await again(['a', 'b', 'd']);
    const save = await button('1 is not Anna, 2 are');
    await user.click(save);
    await again(['a', 'b', 'd']);
    expect((await button('1 is not Anna, 2 are') as HTMLButtonElement).disabled).toBe(true);
    server.on('GET /api/v1/people/anna/faces', { faces: ['e'].map(face) });
    saved.resolve({ undo: 'u' });
    await waitFor(async () => expect((await button('This is Anna') as HTMLButtonElement).disabled).toBe(false));
    expect(server.calls('POST /api/v1/people/anna/faces').map(({ body }) => body)).toEqual([{ are: ['a', 'd'], are_not: ['b'] }]);
  });

  it('goes on with the person into whom somebody was joined', async () => {
    window.scrollTo = vi.fn();
    let left = [face('a')];
    server.on('GET /api/v1/people/before', () => ({ ...anna, unsure: left.length }));
    server.on('GET /api/v1/people/before/faces', () => ({ faces: left }));
    server.on('POST /api/v1/people/anna/faces', () => {
      left = [];
      return { undo: 'u' };
    });
    render(Check, { id: 'before' });
    await user.click(await button('This is Anna'));
    expect(await screen.findByRole('heading', { name: 'All faces are checked' })).toBeTruthy();
  });
});

describe('the details of a photo', () => {
  const [photo] = monthOfPhotos('2024-07', 1).map((one) => ({ ...one, id: 'p', library: library.library_id }));
  const area = { x: 0.1, y: 0.1, width: 0.1, height: 0.1 };
  const details: Details = {
    photo, file: { type: 'image/jpeg', size: 1 }, tags: [], albums: [], may: { change: true, correct: true, trash: true, download: true },
    faces: [
      { face: face('f1'), area, person: { id: 'anna', name: 'Anna' } }, { face: face('f2'), area, person: { id: 'one', name: '' } },
      { face: face('f3'), area, person: { id: 'stranger', name: '', hidden: true } }
    ]
  };
  const props = { photo, changes: 0, readonly: false, onask: () => {}, onmark: () => {}, onchange: async () => true };

  it('name the people in it but no hidden strangers, and let somebody correct them', async () => {
    server.on('GET /api/v1/photos/p', details);
    server.on('GET /api/v1/people/one', one);
    server.on('POST /api/v1/people/anna/faces', { undo: 'u' });
    render(Facts, props);
    expect((await screen.findByRole('link', { name: 'Anna' })).getAttribute('href')).toBe('/people/anna');
    await user.click(await button('Change or remove Anna'));
    await user.click(await button('This is not Anna'));
    await waitFor(() => expect(server.calls('POST /api/v1/people/anna/faces')[0]?.body).toEqual({ are_not: ['f1'] }));
    await waitFor(() => expect(server.calls('GET /api/v1/photos/p')).toHaveLength(2));
    await waitFor(() => expect(screen.queryByRole('button', { name: 'This is not Anna' })).toBeNull());
    await user.click(await button('Who is this?'));
    expect(await screen.findByRole('heading', { name: 'Who is this?' })).toBeTruthy();
  });

  it('let somebody say who it is instead, also without a face to see', async () => {
    server.on('GET /api/v1/photos/p', { ...details, faces: [...details.faces!, { face: { id: 'f8', photo: 'p' }, by_hand: true, person: { id: 'ola', name: 'Ola' } }] });
    server.on('POST /api/v1/people/faces', { undo: 'u' });
    server.on('GET /api/v1/people', answer({ people: [anna, { ...anna, id: 'ola', name: 'Ola' }] }));
    render(Facts, props);
    await user.click(await button('Change or remove Anna'));
    await user.type(await screen.findByLabelText('Name'), 'Ewa{Enter}');
    await waitFor(() => expect(server.calls('POST /api/v1/people/faces')[0]?.body).toEqual({ faces: ['f1'], name: 'Ewa' }));
    await waitFor(() => expect(screen.queryByLabelText('Name')).toBeNull());
    await user.click(await button('Change or remove Ola'));
    expect(await button('Remove the mark for Ola')).toBeTruthy();
    // Whoever it is now is not among the answers.
    expect(await button('Anna')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Ola' })).toBeNull();
  });

  it('take away what somebody has marked, and do not make a stranger of it', async () => {
    server.on('GET /api/v1/photos/p', { ...details, faces: [{ face: { id: 'f9', photo: 'p' }, area, by_hand: true, person: { id: 'anna', name: 'Anna' } }] });
    server.on('DELETE /api/v1/faces/f9', { undo: 'u' });
    render(Facts, props);
    await user.click(await button('Change or remove Anna'));
    await user.click(await button('Remove the mark for Anna'));
    await waitFor(() => expect(server.calls('DELETE /api/v1/faces/f9')).toHaveLength(1));
  });
});
