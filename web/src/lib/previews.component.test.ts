import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { pictureChoices, PreviewStore, type PreviewedPhoto, type Previews } from './previews.svelte';

const picture = (id: string, width = 360) => ({ id, width, height: 240 });
const photo = (name: string, previews: Previews = {}): PreviewedPhoto => ({ asset_id: name, revision_id: `${name}-r1`, previews });

type Question = { asset_ids: string[]; large: boolean; next: boolean };

describe('PreviewStore', () => {
  let questions: Question[];
  let answers: Record<string, Previews>;
  let status: number;
  let store: PreviewStore;

  beforeEach(() => {
    vi.useFakeTimers();
    questions = [];
    answers = {};
    status = 200;
    vi.stubGlobal('fetch', vi.fn(async (_url: string, init: RequestInit) => {
      const question = JSON.parse(String(init.body)) as Question;
      questions.push(question);
      const photos = question.asset_ids.filter((id) => answers[id]).map((id) => photo(id, answers[id]));
      return new Response(JSON.stringify({ photos }), { status });
    }));
    store = new PreviewStore();
    store.signedIn('token');
  });

  afterEach(() => {
    store.signedIn('');
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('asks for all missing pictures at once and stops when they are there', async () => {
    const [first, second] = [photo('a'), photo('b')];
    store.want(first, 'card');
    store.want(second, 'card');
    await vi.advanceTimersByTimeAsync(100);
    expect(questions).toEqual([{ asset_ids: ['a', 'b'], large: false, next: false }]);

    answers = { a: { small: picture('a1') } };
    await vi.advanceTimersByTimeAsync(700);
    expect(store.of(first).small?.id).toBe('a1');
    expect(questions).toHaveLength(2);

    answers = { b: { small: picture('b1') } };
    await vi.advanceTimersByTimeAsync(60_000);
    expect(questions).toHaveLength(3);
    expect(questions[2]!.asset_ids).toEqual(['b']);
  });

  it('asks nothing about pictures that exist, that nobody waits for any more, or that cannot be made', async () => {
    store.want(photo('ready', { medium: picture('m') }), 'card');
    store.want(photo('damaged', { failed: true }), 'viewer');
    store.want(photo('gone'), 'card')();
    await vi.advanceTimersByTimeAsync(60_000);
    expect(questions).toEqual([]);
  });

  it('asks for the open photo before its neighbours', async () => {
    store.want(photo('neighbour', { medium: picture('m') }), 'next');
    store.want(photo('open', { medium: picture('m') }), 'viewer');
    await vi.advanceTimersByTimeAsync(100);
    expect(questions).toEqual([
      { asset_ids: ['open'], large: true, next: false },
      { asset_ids: ['neighbour'], large: true, next: true }
    ]);
  });

  it('waits longer each time and keeps trying after an error', async () => {
    status = 503;
    store.want(photo('a'), 'card');
    await vi.advanceTimersByTimeAsync(30_000);
    expect(questions.length).toBeGreaterThan(5);
    expect(questions.length).toBeLessThan(15);
    status = 200;
    answers = { a: { small: picture('a1') } };
    await vi.advanceTimersByTimeAsync(5_100);
    expect(store.of(photo('a')).small?.id).toBe('a1');
  });

  it('asks again when a file is gone, and gives up when that keeps happening', async () => {
    const lost = photo('a', { small: picture('lost'), medium: picture('m', 768) });
    store.broken(lost, lost.previews.small!);
    expect(store.of(lost)).toEqual({ medium: picture('m', 768) });
    for (let time = 0; time < 3; time += 1) store.broken(lost, picture('m', 768));
    expect(store.of(lost).failed).toBe(true);
  });

  it('forgets everything after signing out, even an answer that is still on its way', async () => {
    const waiting = photo('a');
    answers = { a: { small: picture('a1') } };
    store.want(waiting, 'card');
    vi.advanceTimersByTime(60);
    store.signedIn('');
    await vi.advanceTimersByTimeAsync(10_000);
    expect(store.of(waiting)).toEqual({});
    expect(questions).toHaveLength(1);
  });
});

describe('pictureChoices', () => {
  const [small, medium, large] = [picture('s'), picture('m', 768), picture('l', 2560)];
  it('offers what suits the place, and otherwise whatever there is', () => {
    expect(pictureChoices({ small, medium, large }, 'card')).toEqual([small, medium]);
    expect(pictureChoices({ small, medium, large }, 'viewer')).toEqual([medium, large]);
    expect(pictureChoices({ small }, 'viewer')).toEqual([small]);
    expect(pictureChoices({ large }, 'card')).toEqual([large]);
    expect(pictureChoices({}, 'card')).toEqual([]);
  });

  it('leaves out the medium picture of a panorama, which is smaller than the small one', () => {
    const wide = picture('s', 1080);
    expect(pictureChoices({ small: wide, medium, large }, 'card')).toEqual([wide]);
  });
});
