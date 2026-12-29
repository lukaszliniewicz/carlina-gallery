import { afterEach, expect, it, vi } from 'vitest';
import type { BeforeNavigate } from '$app/navigation';
import { updated } from '$app/state';
import { newest } from './newest';
import { Upload, uploads } from './uploads/uploads.svelte';

const at = (path: string) => ({ url: new URL(path, 'https://photos.example.com') }) as NonNullable<BeforeNavigate['to']>;
const change = { from: at('/'), to: at('/albums?own=1'), shallow: false, willUnload: false };
const update = (current: boolean) => Object.assign(updated, { current });

afterEach(() => {
  update(false);
  uploads.all = [];
});

it('takes the next page from the server after an update, unless something is being uploaded', () => {
  const load = vi.fn();
  newest(change, load);
  expect(load).not.toHaveBeenCalled();

  update(true);
  newest({ ...change, to: at('/?words=beach') }, load);
  newest({ ...change, shallow: true }, load);
  newest({ ...change, willUnload: true }, load);
  newest({ ...change, to: null }, load);
  uploads.all = [new Upload(new File(['1'], 'a.jpg'), { library: 'l', folder: 'f', name: 'Photos' } as never)];
  newest(change, load);
  expect(load).not.toHaveBeenCalled();

  uploads.all = [];
  newest(change, load);
  expect(load.mock.calls).toEqual([['https://photos.example.com/albums?own=1']]);
});
