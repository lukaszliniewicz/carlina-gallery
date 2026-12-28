import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, type RecordedRequest } from '../../test/fake-server';
import { pageOf, questionIn } from '../photos/question';
import { addressOf, conditionOf, conditionsIn, nameOf } from './labels';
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
    expect(questionIn('?tag=t')).toEqual({ selection: { tag: 't' } });
    expect(questionIn('')).toEqual({});
  });

  it('are only those that are known', () => {
    expect(conditionsIn('?is=nonsense&__proto__=x&for=a&tag=t')).toEqual([['tag', 't']]);
  });

  it('come from suggestions, but an album is a page', () => {
    expect(conditionOf({ folder: 'f', subfolders: true })).toEqual(['folder', 'f']);
    expect(conditionOf({ album: 'a' })).toBeUndefined();
  });

  it.each([['2024', '2024'], ['2024-07', 'July 2024'], ['2024-07-19', '19 Jul 2024']])('name the time %s', (taken, name) => {
    expect(nameOf(['taken', taken])).toBe(name);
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
    expect(goto).toHaveBeenLastCalledWith('/photos?place=7');
    render(Labels, { conditions: [['place', '7']] });
    expect(await screen.findByRole('link', { name: 'Remove Hel' })).toBeTruthy();
    expect(server.requests.some(({ path }) => path.endsWith('/labels'))).toBe(false);

    await user.type(screen.getByRole('combobox'), 'he');
    await user.click(await screen.findByRole('option', { name: /Helsinki/ }));
    expect(goto).toHaveBeenLastCalledWith('/albums/a');
  });

  it('takes the words themselves without a choice, and knows what has no name elsewhere', async () => {
    const user = userEvent.setup();
    fakeServer({ 'GET /api/v1/photos/suggestions': { suggestions: [] } });
    render(Search);
    await user.type(screen.getByRole('combobox'), ' two boats {Enter}');
    expect(goto).toHaveBeenLastCalledWith('/photos?words=two+boats');
    await user.type(screen.getByRole('combobox'), 'stars');
    await user.click(await screen.findByRole('option', { name: 'Four stars or more' }));
    expect(goto).toHaveBeenLastCalledWith('/photos?is=four-stars');
  });

  it('asks for names that it does not know, and says when there is none', async () => {
    const server = fakeServer({ 'GET /api/v1/photos/labels': { labels: [{ kind: 'tag', label: 'Sea', condition: { tag: 's' } }, { kind: 'tag', condition: { tag: 'gone' }, missing: true }] } });
    render(Labels, { conditions: [['tag', 's'], ['tag', 'gone'], ['camera', 'X-T5']] });
    await waitFor(() => expect(screen.getAllByRole('link').map((link) => link.getAttribute('aria-label')))
      .toEqual(['Remove Sea', 'Remove No longer there', 'Remove X-T5']));
    expect(JSON.parse(server.requests[0].query.get('selection')!)).toEqual({ all: [{ tag: 's' }, { tag: 'gone' }] });
    expect(addressOf('/photos', [])).toBe('/photos');
  });

  it('finds photos by what they show', async () => {
    const user = userEvent.setup();
    fakeServer({ 'GET /api/v1/photos/suggestions': { suggestions: [{ kind: 'meaning', label: 'two boats', condition: { meaning: 'two boats' } }] } });
    render(Search);
    await user.type(screen.getByRole('combobox'), 'two boats');
    await user.click(await screen.findByRole('option', { name: 'Photos that show “two boats”' }));
    expect(goto).toHaveBeenLastCalledWith('/photos?meaning=two+boats');
    expect(questionIn('?meaning=two+boats&tag=t')).toEqual({
      selection: { all: [{ meaning: 'two boats', best: 500 }, { tag: 't' }] }, sort: 'meaning'
    });
    expect(pageOf('?like=p')).toBe('/photos?like=p');
  });
});
