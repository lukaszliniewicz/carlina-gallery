import { describe, expect, it, vi } from 'vitest';

import {
  getTrash,
  isTrashItem,
  isTrashPage,
  TrashError,
  trashQueryString,
  trashURL,
  type TrashItem
} from './trash';
import type { Fetcher } from './auth';

const assetID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const revisionID = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
const libraryID = 'cccccccc-cccc-4ccc-8ccc-cccccccccccc';

function item(overrides: Partial<TrashItem> = {}): TrashItem {
  return {
    asset_id: assetID,
    current_revision_id: revisionID,
    library_id: libraryID,
    library_name: 'Photos',
    filename: 'lake.jpg',
    width: 1200,
    height: 800,
    trashed_at: '2026-08-21T10:00:00Z',
    lifecycle_state: 'trashed',
    retention_state: 'restorable',
    generation: 2,
    ...overrides
  };
}

describe('Trash API client', () => {
  it('accepts the exact metadata-only page projection and all three lifecycle states', () => {
    for (const lifecycle_state of ['trash_pending', 'trashed', 'restore_pending'] as const) {
      expect(isTrashItem(item({ lifecycle_state }))).toBe(true);
    }
    expect(isTrashPage({ items: [item()], next_cursor: 'opaque-next' })).toBe(true);
    expect(isTrashPage({ items: [item()], source_path: '/private/originals/lake.jpg' })).toBe(false);
    expect(isTrashItem({ ...item(), remote_href: '/trash/private.d17' })).toBe(false);
    expect(isTrashItem({ ...item(), lifecycle_state: 'active' })).toBe(false);
    expect(isTrashItem(item({ retention_state: 'held' }))).toBe(true);
    expect(isTrashItem(item({ retention_state: 'unknown' as never }))).toBe(false);
    expect(isTrashItem({ ...item(), asset_id: 'not-a-uuid' })).toBe(false);
    expect(isTrashItem({ ...item(), trashed_at: 'yesterday' })).toBe(false);
    expect(isTrashItem({ ...item(), generation: -1 })).toBe(false);
  });

  it('allows dimensions to be omitted without inventing media details', () => {
    const { width: _width, height: _height, ...withoutDimensions } = item();
    expect(isTrashItem(withoutDimensions)).toBe(true);
    expect(isTrashItem({ ...item(), width: 0 })).toBe(false);
    expect(isTrashItem({ ...item(), height: '800' })).toBe(false);
    const { retention_state: _retentionState, ...legacyItem } = item();
    expect(isTrashItem(legacyItem)).toBe(true);
  });

  it('builds canonical repeated-library pagination queries', () => {
    expect(trashQueryString({ libraryIDs: [libraryID, assetID], limit: 25, cursor: 'next/page' })).toBe(
      `library_id=${libraryID}&library_id=${assetID}&limit=25&cursor=next%2Fpage`
    );
    expect(trashURL()).toBe('/api/v1/gallery/trash');
    expect(() => trashQueryString({ limit: 0 })).toThrowError(TrashError);
    expect(() => trashQueryString({ limit: 201 })).toThrowError(TrashError);
  });

  it('requests no-store metadata with caller abort support and rejects malformed pages', async () => {
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      expect(init?.cache).toBe('no-store');
      expect(init?.credentials).toBe('same-origin');
      expect(init?.signal).toBeInstanceOf(AbortSignal);
      return new Response(JSON.stringify({ items: [item()] }), { headers: { 'Content-Type': 'application/json' } });
    });
    const controller = new AbortController();
    await expect(getTrash({ libraryIDs: [libraryID], limit: 25 }, fetcher, controller.signal)).resolves.toEqual({ items: [item()] });
    expect(fetcher).toHaveBeenCalledWith(
      `/api/v1/gallery/trash?library_id=${libraryID}&limit=25`,
      expect.objectContaining({ cache: 'no-store', credentials: 'same-origin', signal: expect.any(AbortSignal) })
    );

    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ items: [{ ...item(), secret: true }] }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getTrash({}, malformed)).rejects.toMatchObject({ code: 'invalid_trash_page', status: 200 });
  });

  it('maps server errors to the closed browser-safe Trash vocabulary', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ error: { code: 'private_path', message: '/private' } }), { status: 403, headers: { 'Content-Type': 'application/json' } }));
    await expect(getTrash({}, fetcher)).rejects.toMatchObject({ code: 'trash_access_denied', status: 403 });

    const forbidden: Fetcher = vi.fn(async () => new Response(JSON.stringify({ error: { code: 'trash_access_forbidden' } }), { status: 403, headers: { 'Content-Type': 'application/json' } }));
    await expect(getTrash({}, forbidden)).rejects.toMatchObject({ code: 'trash_access_forbidden', status: 403 });
    const failed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ error: { code: 'trash_query_failed' } }), { status: 500, headers: { 'Content-Type': 'application/json' } }));
    await expect(getTrash({}, failed)).rejects.toMatchObject({ code: 'trash_query_failed', status: 500 });
  });
});
