import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, type RecordedRequest } from '../../test/fake-server';
import Search from './Search.svelte';

const goto = vi.hoisted(() => vi.fn());
vi.mock('$app/navigation', async (original) => ({ ...(await original()), goto }));

beforeEach(() => {
  goto.mockReset();
  localStorage.clear();
  history.pushState({}, '', '/');
});

const things = [
  { kind: 'person', label: 'John Smith', condition: { person: 'smith' }, photos: 40 }, { kind: 'person', label: 'John', condition: { person: 'one' }, photos: 7 },
  { kind: 'person', label: 'John (Friends)', condition: { person: 'two' }, photos: 2 }, { kind: 'camera', label: 'Xiaomi', condition: { camera: 'Xiaomi' }, photos: 9 },
  { kind: 'place', label: 'Sopot', condition: { place: 5 }, photos: 12 }, { kind: 'date', label: 'July 2024', condition: { taken: '2024-07' }, photos: 3 }
];

function serve(knowing = false) {
  return fakeServer({
    'GET /api/v1/photos/looks': { models: [] }, 'GET /api/v1/photos/labels': { labels: [] },
    'GET /api/v1/photos/suggestions': ({ query }: RecordedRequest) => {
      const [text, kind] = [query.get('text')!.toLowerCase(), query.get('kind')];
      if (kind === 'meaning') return { suggestions: knowing ? [{ kind: 'meaning', label: text, condition: { meaning: text } }] : [] };
      return { suggestions: things.filter((one) => (!kind || one.kind === kind) && one.label.toLowerCase().includes(text))
        .map((one) => ({ ...one, ...(one.label.toLowerCase().replace(' (friends)', '') === text && { exact: true }) })) };
    }
  });
}

function open() {
  const user = userEvent.setup();
  render(Search);
  const field = screen.getByRole<HTMLInputElement>('combobox');
  return { user, field, options: () => screen.queryAllByRole('option').map(({ textContent }) => textContent.replace(/\s+/g, ' ').trim()) };
}

describe('a line with conditions', () => {
  it('stays in the field until Enter makes all its labels at once', async () => {
    const server = serve();
    history.pushState({}, '', '/?place=5&-person=smith');
    const { user, field, options } = open();
    await user.type(field, 'person:john');
    await user.click(await screen.findByRole('option', { name: /^John Smith/ }));
    expect([field.value, document.activeElement, goto.mock.calls.length]).toEqual(['person:"John Smith" ', field, 0]);
    await waitFor(() => expect(options()).toEqual(['Photos: John Smith']));
    // Who is to be left out does not have to be in the photos of the page, but everybody else has.
    const asked = (kind: string) => server.requests.filter(({ query }) => query.get('kind') === kind);
    expect(JSON.parse(asked('person')[0].query.get('selection')!)).toEqual({ all: [{ place: 5 }, { not: { person: 'smith' } }] });
    await user.type(field, '-camera:xia');
    await screen.findByRole('option', { name: /^Xiaomi/ });
    await waitFor(() => expect(options()[0]).toBe('Photos: John Smith, not Xiaomi'));
    expect(asked('camera').some(({ query }) => query.has('selection'))).toBe(false);
    await user.keyboard('{ArrowDown}{ArrowDown}{Enter}');
    expect(field.value).toBe('person:"John Smith" -camera:"Xiaomi" ');
    await user.keyboard('{Enter}');
    await waitFor(() => expect(goto.mock.calls).toEqual([['/?place=5&person=smith&-camera=Xiaomi']]));
    expect(field.value).toBe('');
  });

  it('makes one label of two people with OR between them, who do not have to be in the same photo', async () => {
    const server = serve();
    const { user, field, options } = open();
    await user.type(field, 'format:jpeg person:"John Smith" OR person:john');
    await user.click(await screen.findByRole('option', { name: /^John\s*7/ }));
    await waitFor(() => expect(options()).toEqual(['Photos: JPEG files, (John Smith or John)']));
    const within = server.requests.filter(({ query }) => query.get('kind') === 'person' && query.has('selection')).map(({ query }) => query.get('selection'));
    expect([...new Set(within)]).toEqual(['{"type":"jpg"}']);
    await user.keyboard('{Enter}');
    await waitFor(() => expect(goto.mock.calls).toEqual([['/?type=jpg&person=smith.or.one']]));
  });

  it('waits for the names when somebody is quick', async () => {
    serve();
    const { user, field } = open();
    await user.type(field, 'after:2020 before:"July 2024" camera:xiaomi two boats{Enter}');
    await waitFor(() => expect(goto.mock.calls).toEqual([['/?words=two+boats&taken=2020-01-01..2024-06-30&camera=Xiaomi']]));
  });

  it('offers to look at what the photos show', async () => {
    serve(true);
    const { user, field } = open();
    await user.type(field, 'boats place:sopot');
    await user.click(await screen.findByRole('option', { name: 'Photos that show “boats”: Sopot' }));
    await waitFor(() => expect(goto.mock.calls).toEqual([['/?meaning=boats&place=5']]));
  });

  it('says what is not clear, and keeps the line', async () => {
    serve();
    const { user, field, options } = open();
    await user.type(field, 'person:john after:2020{Enter}');
    expect((await screen.findByRole('alert')).textContent).toBe('Several things are called “john”. Choose one from the list.');
    expect([field.value, field.selectionStart]).toEqual(['person:john after:2020', 12]);
    // The list is for this name, and the line goes on after it.
    await waitFor(() => expect(options()).toEqual(['John Smith40 photos', 'John7 photos', 'John (Friends)2 photos']));
    await user.click(screen.getByRole('option', { name: /^John \(Friends\)/ }));
    expect(field.value).toBe('person:"John (Friends)" after:2020');
    expect(screen.queryByRole('alert')).toBeNull();
    await user.keyboard('{Enter}');
    await waitFor(() => expect(goto.mock.calls).toEqual([['/?person=two&taken=2020-01-01..']]));

    await user.type(field, 'tag:Sae{Enter}');
    expect((await screen.findByRole('alert')).textContent).toBe('There is no tag called “Sae”.');
    expect(goto).toHaveBeenCalledTimes(1);
  });

  it('offers formats and stars, and what fits a text beside a condition', async () => {
    serve();
    const { user, field, options } = open();
    await user.type(field, 'format:j');
    await waitFor(() => expect(options().slice(1)).toEqual(['JPEG files', 'JPEG XL files']));
    await user.clear(field);
    await user.type(field, 'stars:');
    expect(options()).toHaveLength(5);
    await user.keyboard('{ArrowDown}{ArrowDown}{ArrowDown}{Enter}');
    expect(field.value).toBe('stars:"3" ');
    await user.type(field, 'sop');
    await user.click(await screen.findByRole('option', { name: /^Sopot/ }));
    expect(field.value).toBe('stars:"3" place:"Sopot" ');
  });

  it('offers what a photo can have, and says what is missing behind a minus', async () => {
    serve();
    const { user, field, options } = open();
    await user.type(field, 'has:');
    expect(options()).toEqual(['A face found', 'Text read in it', 'With a caption', 'With a date', 'With a known camera', 'With a tag', 'In an album', 'With a place']);
    await user.clear(field);
    await user.type(field, '-has:');
    expect(options()).toEqual(['No face found', 'No text read in it', 'Without a caption', 'Without a date', 'Without a known camera', 'Without a tag', 'In no album', 'Without a place']);
    await user.keyboard('{ArrowDown}{Enter}');
    expect(field.value).toBe('-has:"people" ');
  });

  it('is emptied only by the second Escape, or by its button', async () => {
    serve();
    const { user, field, options } = open();
    await user.type(field, 'person:john');
    await user.keyboard('{Escape}');
    expect([field.value, options()]).toEqual(['person:john', []]);
    await user.keyboard('{Escape}');
    expect(field.value).toBe('');
    await user.type(field, 'boats');
    await user.click(screen.getByRole('button', { name: 'Empty the field' }));
    expect([field.value, document.activeElement]).toEqual(['', field]);
  });

  it('goes on in the window with more choices', async () => {
    serve();
    const { user, field } = open();
    await user.type(field, 'boats -camera:xiaomi after:2020');
    await user.click(screen.getByRole('button', { name: 'Search with more choices' }));
    await screen.findByRole('dialog', { name: 'Search' });
    expect([screen.getByLabelText<HTMLInputElement>('Look for').value, screen.getByLabelText<HTMLInputElement>('Taken from').value]).toEqual(['boats', '2020-01-01']);
    expect(screen.getByRole('button', { name: 'Not Xiaomi' })).toBeTruthy();
  });

  it('does not go on in the window with a line that is not clear', async () => {
    serve();
    const { user, field } = open();
    await user.type(field, 'person:john camera:xiaomi');
    await user.click(screen.getByRole('button', { name: 'Search with more choices' }));
    expect((await screen.findByRole('alert')).textContent).toMatch(/^Several things are called “john”/);
    expect([screen.queryByRole('dialog'), field.value]).toEqual([null, 'person:john camera:xiaomi']);
  });

  it('does not offer a search that Enter refuses', async () => {
    serve();
    const { user, field, options } = open();
    await user.type(field, 'camera:xiaomi OR person:"John Smith"');
    await waitFor(() => expect(options()).toEqual([]));
    await user.keyboard('{Enter}');
    expect((await screen.findByRole('alert')).textContent).toMatch(/^OR only works/);
  });

  it('tells somebody who cannot see the list how it is understood', async () => {
    serve();
    const { user, field } = open();
    await user.type(field, 'camera:xiaomi');
    await waitFor(() => expect(document.querySelector('[aria-live]')?.textContent).toBe('Photos: Xiaomi. One suggestion'), { timeout: 3000 });
  });
});
