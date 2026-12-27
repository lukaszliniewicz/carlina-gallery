import { describe, expect, it, vi } from 'vitest';

import {
  createSearchResult,
  getSearchResultTimeline,
  groupSearchResultItems,
  isSearchResultCreation,
  normalizeSearchQuery,
  normalizeSearchResultID
} from './search-results';
import type { Fetcher } from './auth';

const resultID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const libraryID = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';

describe('Search result API client', () => {
  it('preserves frozen relevance order instead of regrouping by date', () => {
    const ranked = [
      { id: 'a', month: 'January' },
      { id: 'b', month: 'February' },
      { id: 'c', month: 'January' }
    ];
    const groups = groupSearchResultItems(ranked);
    expect(groups).toHaveLength(1);
    expect(groups[0].label).toBe('Relevance');
    expect(groups[0].items.map((item) => item.id)).toEqual(['a', 'b', 'c']);
  });

  it('creates an opaque result with an exact body, CSRF, no-store, and no URL query text', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ result_id: resultID }), { status: 200 }));
    await expect(createSearchResult('  mountain   lake  ', [libraryID], 'csrf-token', fetcher)).resolves.toBe(resultID);
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/search/results');
    expect(init).toEqual(expect.objectContaining({
      method: 'POST',
      credentials: 'same-origin',
      cache: 'no-store',
      body: JSON.stringify({ query: 'mountain lake', library_ids: [libraryID] }),
      headers: {
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-CSRF-Token': 'csrf-token'
      }
    }));
    expect(String(url)).not.toContain('mountain');
    expect(String(url)).not.toContain('lake');
  });

  it('strictly validates the opaque creation response and canonicalizes only UUIDs', () => {
    expect(isSearchResultCreation({ result_id: resultID })).toBe(true);
    expect(isSearchResultCreation({ result_id: resultID, query: 'private' })).toBe(false);
    expect(normalizeSearchResultID(resultID.toUpperCase())).toBe(resultID);
    expect(normalizeSearchResultID('aaaaaaaa-aaaa-0aaa-8aaa-aaaaaaaaaaaa')).toBeUndefined();
    expect(normalizeSearchResultID('aaaaaaaa-aaaa-4aaa-7aaa-aaaaaaaaaaaa')).toBeUndefined();
    expect(normalizeSearchResultID('private search')).toBeUndefined();
    expect(normalizeSearchQuery('  cafe\u0301  lake ')).toBe('café lake');
    expect(normalizeSearchQuery('search\ntext')).toBeUndefined();
  });

  it('loads an ordinary safe Timeline with only bounded pagination parameters', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ items: [] }), { status: 200 }));
    await expect(getSearchResultTimeline(resultID, { limit: 24, cursor: 'opaque cursor' }, fetcher)).resolves.toEqual({ items: [] });
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe(`/api/v1/search/results/${resultID}?limit=24&cursor=opaque+cursor`);
    expect(init).toEqual(expect.objectContaining({ credentials: 'same-origin', cache: 'no-store' }));
    expect(String(url)).not.toMatch(/(?:query|score|rank|library_id|source|path)/i);
  });

  it('uses generic errors without echoing raw query or server details', async () => {
    const rawQuery = 'private person search';
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ error: { code: 'secret', message: rawQuery } }), { status: 400 }));
    await expect(createSearchResult(rawQuery, undefined, 'csrf-token', fetcher)).rejects.toThrow('Search could not be opened.');
    await expect(createSearchResult(rawQuery, undefined, 'csrf-token', fetcher)).rejects.not.toThrow(rawQuery);
  });
});
