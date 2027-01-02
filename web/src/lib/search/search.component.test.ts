import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, status, type RecordedRequest } from '../../test/fake-server';
import { library, session, uuid } from '../../test/fixtures';
import { pageOf, questionIn } from '../photos/question';
import { session as current } from '../session.svelte';
import { addressOf, conditionOf, conditionsIn, nameOf, remember, sentence } from './labels';
import Labels from './Labels.svelte';
import Search from './Search.svelte';

const goto = vi.hoisted(() => vi.fn());
vi.mock('$app/navigation', async (original) => ({ ...(await original()), goto }));

beforeEach(() => goto.mockReset());

describe('conditions in an address', () => {
  it('become a question, and lead back to the same page', () => {
    const search = '?favourites=&place=3099828&taken=2024-07&folder=f&is=no-place&words=two+boats';
    expect(questionIn(search)).toEqual({ selection: { all: [
      { favourite: 'mine' }, { place: 3099828 }, { taken: '2024-07' }, { folder: 'f', subfolders: true }, { not: { located: true } }, { words: 'two boats' }
    ] } });
    expect(pageOf(search)).toBe('/favourites?place=3099828&taken=2024-07&folder=f&is=no-place&words=two+boats');
    expect(questionIn('?tag=t')).toEqual({ selection: { tag: 't', below: true } });
    expect(questionIn('')).toEqual({});
  });

  it('mean one or the other where a photo can only have one', () => {
    expect(questionIn('?taken=2023&tag=a&place=7&taken=2024-summer&tag=b&country=PL').selection).toEqual({ all: [
      { any: [{ taken: '2023' }, { taken: '2024-summer' }] }, { tag: 'a', below: true }, { any: [{ place: 7 }, { country: 'PL' }] }, { tag: 'b', below: true }
    ] });
    expect(nameOf(['country', 'PL'])).toBe('Poland');
  });

  it('keep the words of a file name together', () => {
    expect(questionIn('?name=my+trip&-name=IMG').selection).toEqual({ all: [{ name: '"my trip"' }, { not: { name: 'IMG' } }] });
    expect([nameOf(['name', 'my trip']), sentence([{ condition: { name: '"my trip"' } }])]).toEqual(['“my trip” in the file name', '“my trip” in the file name']);
  });

  it('can name several things of which one is enough, or which are all left out', () => {
    const search = '?tag=a.or.b&-person=c.or.d&in-album=e.or.e';
    expect(questionIn(search).selection).toEqual({ all: [
      { any: [{ tag: 'a', below: true }, { tag: 'b', below: true }] }, { not: { person: 'c' } }, { not: { person: 'd' } }, { album: 'e' }
    ] });
    expect(pageOf(search)).toBe(`/${search}`);
    remember({ condition: { tag: 'a', below: true }, label: 'Sea' });
    expect([nameOf(['tag', 'a.or.b']), nameOf(['tag', 'a.or.b'], 'gone')]).toEqual([undefined, 'Sea or gone']);
    remember({ condition: { tag: 'b', below: true }, label: 'Beach' });
    expect([nameOf(['tag', 'a.or.b']), nameOf(['-tag', 'a.or.b'])]).toEqual(['Sea or Beach', 'Not Sea or Beach']);
    // What a photo has only one of already has an “or” between its labels.
    expect(questionIn('?camera=A.or.B').selection).toEqual({ camera: 'A.or.B' });
  });

  it('can have another order if there is one thing that the photos show', () => {
    expect(questionIn('?meaning=boats&order=newest')).toEqual({ selection: { meaning: 'boats', best: 500 }, sort: 'meaning', byDate: true });
    expect(questionIn('?order=oldest&meaning=boats&tag=t')).toMatchObject({ sort: 'meaning', byDate: true, oldestFirst: true });
    expect(pageOf('?meaning=boats&order=oldest')).toBe('/?meaning=boats&order=oldest');
    // A model can look at them again, and the address says how many it sees.
    expect(pageOf('?meaning=boats&with=home&look=50&order=newest')).toBe('/?meaning=boats&order=newest&look=50&with=home');
    expect(pageOf('?meaning=boats&look=501')).toBe('/?meaning=boats');
    expect(pageOf('?meaning=boats&with=home')).toBe('/?meaning=boats');
    for (const without of ['?meaning=boats&order=best', '?meaning=boats&order=x', '?meaning=a&meaning=b&order=newest', '?like=p&order=newest', '?tag=t&order=newest']) {
      expect(questionIn(without)).not.toHaveProperty('byDate');
      expect(pageOf(without)).not.toContain('order');
    }
  });

  it('are only those that are known', () => {
    expect(conditionsIn('?is=nonsense&__proto__=x&for=a&country=Poland&tag=t')).toEqual([['tag', 't']]);
    expect(conditionsIn('?tag=t&camera=X-T5&tag=t')).toEqual([['tag', 't'], ['camera', 'X-T5']]);
  });

  it('do not tell the next person what the last one could see', () => {
    current.signedIn(session());
    remember({ label: 'Anna', condition: { uploader: 'u' } });
    expect(nameOf(['uploader', 'u'])).toBe('Added by Anna');
    current.signedIn({ ...session(), user: { ...session().user, id: uuid(99) } });
    expect(nameOf(['uploader', 'u'])).toBeUndefined();
  });

  it('come from suggestions, but an album is a page', () => {
    expect(conditionOf({ folder: 'f', subfolders: true })).toEqual(['folder', 'f']);
    expect(conditionOf({ album: 'a' })).toBeUndefined();
  });

  it('know what was added lately', () => {
    const { selection } = questionIn('?is=recent') as { selection: { added: { from: string } } };
    expect((Date.now() - Date.parse(selection.added.from)) / 86_400_000).toBeCloseTo(30, -1);
    expect([questionIn('?added=2026-12-27').selection, nameOf(['added', '2026-12-27'])]).toEqual([{ added: '2026-12-27' }, 'Added on 27 Dec 2026']);
  });

  it('can be an album, a kind of file and a period', () => {
    const search = '?in-album=a&type=jpg&type=heic&taken=2024-07-01..2024-07-14&is=two-stars';
    expect(questionIn(search).selection).toEqual({ all: [
      { album: 'a' }, { any: [{ type: 'jpg' }, { type: 'heic' }] }, { taken: { from: '2024-07-01', before: '2024-07-15' } }, { rating: { min: 2 } }
    ] });
    expect(pageOf(search)).toBe(`/${search}`);
    expect(questionIn('?taken=..2023-12-31').selection).toEqual({ taken: { before: '2024-01-01' } });
    expect(questionIn('?taken=2024-07-01..').selection).toEqual({ taken: { from: '2024-07-01' } });
    expect(conditionsIn('?type=exe&taken=..&taken=2024-07-14..2024-07-01&taken=2024..2025&taken=2024-07-01..2024-02-30&added=2024-07-01..')).toEqual([]);
    remember({ label: 'Summer', condition: { album: 'a' } });
    expect(conditionsIn('?in-album=a&type=jpg').map((one) => nameOf(one))).toEqual(['Summer', 'JPEG files']);
  });

  it('can leave something out, which is never an alternative', () => {
    const search = '?person=john&-camera=Xiaomi&-camera=Canon&camera=X-T5&-folder=f&-is=raw';
    expect(questionIn(search).selection).toEqual({ all: [
      { person: 'john' }, { not: { camera: 'Xiaomi' } }, { not: { camera: 'Canon' } }, { camera: 'X-T5' }, { not: { folder: 'f', subfolders: true } }, { not: { type: 'raw' } }
    ] });
    expect(pageOf(search)).toBe(`/${search}`);
    expect(nameOf(['-camera', 'Xiaomi'])).toBe('Not Xiaomi');
    expect(nameOf(['-tag', 'nobody knows it'])).toBeUndefined();
    // No model can say what a photo does not show.
    expect(conditionsIn('?-meaning=people&-like=p&-type=exe&--tag=t&-for=a&-=x')).toEqual([]);
  });

  it('take a period as its limits, and RAW as a kind of file', () => {
    expect(questionIn('?taken=2020-01-01..&taken=..2022-12-31&taken=2021&taken=2022').selection).toEqual({ all: [
      { taken: { from: '2020-01-01' } }, { taken: { before: '2023-01-01' } }, { any: [{ taken: '2021' }, { taken: '2022' }] }
    ] });
    expect(questionIn('?is=raw&type=jpg&is=two-stars').selection).toEqual({ all: [{ any: [{ type: 'raw' }, { type: 'jpg' }] }, { rating: { min: 2 } }] });
  });

  it.each([
    ['2024', '2024'], ['2024-07', 'July 2024'], ['2024-07-19', '19 Jul 2024'], ['2024-07-01..2024-07-14', '1 – 14 July 2024'],
    ['2024-07-01..', 'Taken since 1 Jul 2024'], ['..2024-07-01', 'Taken up to 1 Jul 2024']
  ])('name the time %s', (taken, name) => {
    expect(nameOf(['taken', taken])?.replace(/\s/g, ' ')).toBe(name);
  });
});

describe('search', () => {
  it('suggests, goes there with the arrows, and does not ask for a name that it knows', async () => {
    const user = userEvent.setup();
    const server = fakeServer({
      'GET /api/v1/photos/suggestions': ({ query }: RecordedRequest) => ({ suggestions: query.get('text') === 'he' ? [
        { kind: 'place', label: 'Hel', condition: { place: 7 }, photos: 120 }, { kind: 'album', label: 'Helsinki', condition: { album: 'a' } }
      ] : [] })
    });
    render(Search);
    await user.keyboard('/');
    await user.type(screen.getByRole('combobox'), 'he');
    expect((await screen.findByRole('option', { name: /^Hel 120|^Hel120/ })).textContent).toContain('120 photos');
    await user.keyboard('{ArrowDown}{ArrowDown}{Enter}');
    expect(goto).toHaveBeenLastCalledWith('/?place=7');
    render(Labels, { conditions: [['place', '7']] });
    expect(await screen.findByRole('link', { name: 'Remove Hel' })).toBeTruthy();
    expect(server.requests.some(({ path }) => path.endsWith('/labels'))).toBe(false);

    await user.type(screen.getByRole('combobox'), 'he');
    await user.click(await screen.findByRole('option', { name: /Helsinki/ }));
    expect(goto).toHaveBeenLastCalledWith('/albums/a');
  });

  it('has the new name of a tag after somebody has renamed it', async () => {
    const user = userEvent.setup();
    remember({ condition: { tag: 'b' }, label: 'Boat' });
    fakeServer({ 'GET /api/v1/photos/suggestions': { suggestions: [{ kind: 'tag', label: 'Ship', condition: { tag: 'b' }, photos: 3 }] } });
    render(Search);
    await user.type(screen.getByRole('combobox'), 'sh');
    expect(await screen.findByRole('option', { name: /Ship/ })).toBeTruthy();
    expect(screen.queryByRole('option', { name: /Boat/ })).toBeNull();
  });

  it('suggests only what is among the favourites on their page', async () => {
    history.pushState({}, '', '/favourites?tag=t');
    const server = fakeServer({ 'GET /api/v1/photos/suggestions': { suggestions: [] } });
    render(Search);
    await userEvent.setup().click(screen.getByRole('combobox'));
    await waitFor(() => expect(server.requests).toHaveLength(1));
    expect(JSON.parse(server.requests[0].query.get('selection')!)).toEqual({ all: [{ favourite: 'mine' }, { tag: 't', below: true }] });
    history.pushState({}, '', '/');
  });

  it('offers the libraries when there are several', async () => {
    const user = userEvent.setup();
    fakeServer({ 'GET /api/v1/photos/suggestions': { suggestions: [] } });
    current.signedIn(session({ memberships: [library, { ...library, library_id: uuid(200), library_name: 'Only mine' }] }));
    render(Search);
    await user.click(screen.getByRole('combobox'));
    expect(await screen.findByRole('option', { name: 'Everything in My photos' })).toBeTruthy();
    await user.type(screen.getByRole('combobox'), 'only');
    await user.click(await screen.findByRole('option', { name: 'Everything in Only mine' }));
    expect(goto).toHaveBeenLastCalledWith(`/?library=${uuid(200)}`);
    expect(questionIn(`?library=${uuid(200)}`)).toEqual({ selection: { library: uuid(200) } });
    current.signedIn(session());
  });

  it('tells folders and albums apart that have the same name', async () => {
    const user = userEvent.setup();
    fakeServer({ 'GET /api/v1/photos/suggestions': { suggestions: [
      { kind: 'date', label: '2024', condition: { taken: '2024' } },
      { kind: 'folder', label: '2024', condition: { folder: 'a', subfolders: true } }, { kind: 'folder', label: '2024', condition: { folder: 'b', subfolders: true }, photos: 300 },
      { kind: 'album', label: '2024', condition: { album: 'c' } }, { kind: 'album', label: '2024', condition: { album: 'd' } }
    ] } });
    render(Search);
    await user.type(screen.getByRole('combobox'), '2024');
    expect(await screen.findAllByRole('option')).toHaveLength(6);
    await user.keyboard('{ArrowDown}{ArrowDown}{ArrowDown}{ArrowDown}{Enter}');
    expect(goto).toHaveBeenLastCalledWith('/?folder=b');
  });

  it('takes the words themselves without a choice, and knows what has no name elsewhere', async () => {
    const user = userEvent.setup();
    fakeServer({ 'GET /api/v1/photos/suggestions': { suggestions: [] } });
    render(Search);
    await user.type(screen.getByRole('combobox'), ' two boats {Enter}');
    expect(goto).toHaveBeenLastCalledWith('/?words=two+boats');
    await user.type(screen.getByRole('combobox'), 'stars');
    await user.click(await screen.findByRole('option', { name: 'Four stars or more' }));
    expect(goto).toHaveBeenLastCalledWith('/?is=four-stars');
  });

  it('have words for faces without a name, which only the server and programs ask for', () => {
    expect(sentence([{ condition: { country: 'PL' }, label: 'Poland' }, { condition: { person: null } }])).toBe('Poland, Faces without a name');
  });

  it('say what an album leaves out', () => {
    expect(sentence([
      { condition: { person: 'j' }, label: 'John' }, { condition: { not: { tag: 'm', below: true } }, label: 'Meme' }, { condition: { not: { type: 'heic' } } }, { condition: { not: { located: true } } },
      { condition: { not: { camera: 'Xiaomi' } }, label: 'Xiaomi' }, { condition: { not: { tag: 'x', below: true } }, missing: true }
    ])).toBe('John, not Meme, not HEIC files, Without a place, not Xiaomi, No longer there');
    // The name belongs to the tag itself, and not to its opposite.
    expect(nameOf(['tag', 'm'])).toBe('Meme');
  });

  it('have words for a part of the map and for a day from which on photos count', () => {
    expect(sentence([
      { condition: { place: { west: 18, south: 54, east: 19, north: 55 } } }, { condition: { taken: '2024' }, label: '2024' }, { condition: { added: { from: '2026-11-29' } } }
    ])).toBe('Part of the map, 2024, Added since 29 Nov 2026');
    expect(sentence([
      { condition: { album: 'a' }, label: 'Summer' }, { condition: { taken: { from: '2024-07-01', before: '2024-07-15' } } }, { condition: { taken: { before: '2023-01-01' } } },
      { condition: { type: 'heic' } }, { condition: { rating: { min: 3 } } }
    ]).replace(/\s/g, ' ')).toBe('Summer, 1 – 14 July 2024, Taken up to 31 Dec 2022, HEIC files, Three stars or more');
    const added = (when: object) => sentence([{ condition: { added: when } }, { condition: { camera: 'X-T5' }, or: true }]);
    expect(added({ from: '2026-11-29', before: '2026-11-30' })).toBe('Added 29 November 2026 or X-T5');
    expect(added({ from: '2026-11-29T10:00:00', before: '2026-12-03T10:00:00' })).toMatch(/^Added 29 November\s–\s3 December 2026 or X-T5$/);
    expect(added({ from: '2026-11-29T10:00:00' })).toBe('Added since 29 Nov 2026 or X-T5');
    expect(added({ before: '2026-11-30' })).toBe('Added up to 29 Nov 2026 or X-T5');
    // The last day can be one of which only a moment counts.
    expect(added({ before: '2026-11-30T00:00:00' })).toBe('Added up to 29 Nov 2026 or X-T5');
    expect(added({ before: '2026-11-30T00:00:00.5' })).toBe('Added up to 30 Nov 2026 or X-T5');
    expect(added({ from: '2026-11-30', before: '2026-11-30T00:00:30' })).toBe('Added 30 November 2026 or X-T5');
  });

  it('asks for names that it does not know, and says when there is none', async () => {
    const server = fakeServer({ 'GET /api/v1/photos/labels': { labels: [{ kind: 'tag', label: 'Sea', condition: { tag: 's' } }, { kind: 'tag', condition: { tag: 'gone' }, missing: true }] } });
    render(Labels, { conditions: [['tag', 's'], ['tag', 'gone'], ['camera', 'X-T5']] });
    // What is gone can only be taken away.
    await waitFor(() => expect(screen.getAllByRole('link').map((link) => link.getAttribute('aria-label') ?? link.textContent))
      .toEqual(['Sea', 'Remove Sea', 'Remove No longer there', 'X-T5', 'Remove X-T5']));
    expect(JSON.parse(server.requests[0].query.get('selection')!)).toEqual({ all: [{ tag: 's', below: true }, { tag: 'gone', below: true }] });
    expect(addressOf('/', [])).toBe('/');
  });

  it('does not say that something is gone when nobody could ask', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const server = fakeServer({ 'GET /api/v1/photos/labels': status(503) });
    render(Labels, { conditions: [['tag', 'later']] });
    await vi.waitFor(() => expect(server.requests).toHaveLength(1));
    await vi.advanceTimersByTimeAsync(100);
    expect(screen.getByRole('link', { name: 'Remove …' })).toBeTruthy();
    server.on('GET /api/v1/photos/labels', { labels: [{ kind: 'tag', label: 'Later', condition: { tag: 'later' } }] });
    await vi.advanceTimersByTimeAsync(5100);
    await waitFor(() => expect(screen.getByRole('link', { name: 'Later' })).toBeTruthy());
    vi.useRealTimers();
  });

  it('turns a label round, and back', async () => {
    const server = fakeServer({ 'GET /api/v1/photos/labels': { labels: [{ kind: 'tag', label: 'Meme', condition: { tag: 'meme' } }] } });
    render(Labels, { conditions: [['person', 'john'], ['-tag', 'meme'], ['meaning', 'boats'], ['is', 'no-place']] });
    const left = await screen.findByRole('link', { name: 'Not Meme' });
    expect([left.getAttribute('href'), left.title]).toEqual(['/?person=john&tag=meme&meaning=boats&is=no-place', 'Show only these photos']);
    expect(screen.getByRole('link', { name: 'Remove Not Meme' }).getAttribute('href')).toBe('/?person=john&meaning=boats&is=no-place');
    // Without a place, turned round, has a name of its own.
    expect(screen.getByRole('link', { name: 'Without a place' }).getAttribute('href')).toBe('/?person=john&-tag=meme&meaning=boats&is=located');
    expect(screen.queryByRole('link', { name: 'Photos that show “boats”' })).toBeNull();
    // The name is that of the tag, whether its photos are there or not.
    expect(JSON.parse(server.requests[0].query.get('selection')!)).toEqual({ all: [{ person: 'john' }, { tag: 'meme', below: true }] });
  });

  it('shows what somebody chooses although it was left out before', async () => {
    const user = userEvent.setup();
    history.pushState({}, '', '/?-tag=b&camera=X-T5');
    fakeServer({ 'GET /api/v1/photos/suggestions': { suggestions: [{ kind: 'tag', label: 'Boat', condition: { tag: 'b' }, photos: 3 }] } });
    render(Search);
    await user.type(screen.getByRole('combobox'), 'boat');
    await user.click(await screen.findByRole('option', { name: /^Boat/ }));
    expect(goto).toHaveBeenLastCalledWith('/?camera=X-T5&tag=b');
    history.pushState({}, '', '/');
  });

  it('finds photos by what they show', async () => {
    const user = userEvent.setup();
    fakeServer({ 'GET /api/v1/photos/suggestions': { suggestions: [{ kind: 'meaning', label: 'two boats', condition: { meaning: 'two boats' } }] } });
    render(Search);
    await user.type(screen.getByRole('combobox'), 'two boats');
    await user.click(await screen.findByRole('option', { name: 'Photos that show “two boats”' }));
    expect(goto).toHaveBeenLastCalledWith('/?meaning=two+boats');
    expect(questionIn('?meaning=two+boats&tag=t')).toEqual({
      selection: { all: [{ meaning: 'two boats', best: 500 }, { tag: 't', below: true }] }, sort: 'meaning'
    });
    // No calendar has these days.
    expect(conditionsIn('?added=2026-12-32&taken=2026-02-30&taken=2026-13&taken=2026&taken=2026-07&taken=2024-winter&added=2026-12-27')).toEqual([
      ['taken', '2026'], ['taken', '2026-07'], ['taken', '2024-winter'], ['added', '2026-12-27']
    ]);
    // The server has no order for two of them.
    expect(questionIn('?meaning=boats&meaning=sunset')).toEqual({ selection: { all: [{ meaning: 'boats', best: 500 }, { meaning: 'sunset', best: 500 }] } });
    expect(pageOf('?like=p')).toBe('/?like=p');
  });
});
