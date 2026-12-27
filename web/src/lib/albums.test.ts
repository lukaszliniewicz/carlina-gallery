import { describe, expect, it, vi } from 'vitest';

import {
  createAlbum,
  getAlbumCaptionStatus,
  getAlbumItems,
  getAlbumStatus,
  isAlbumItemPage,
  isAlbumItemPageV2,
  isAlbumItemPageV3,
  isAlbumPage,
  isAlbumPageV2,
  isAlbumPageV3,
  isAlbumStatus,
  isAlbumStatusV2,
  isAlbumStatusV3,
  isMemberCaptionStatus,
  listAlbums,
  reorderBeforeOrdinal,
  updateAlbum,
  type AlbumStatus
} from './albums';
import type { Fetcher } from './auth';

const libraryID = '00000000-0000-4000-8000-000000000001';
const albumID = '00000000-0000-4000-8000-000000000002';
const revisionID = '00000000-0000-4000-8000-000000000003';
const assetID = '00000000-0000-4000-8000-000000000004';
const createdAt = '2026-08-20T10:00:00Z';

describe('album API client', () => {
  it('keeps legacy album reads on v1 by default', async () => {
    const fetcher: Fetcher = vi.fn(async () => json(albumPage()));
    await expect(listAlbums(libraryID, 'opaque cursor/+=', 25, fetcher)).resolves.toMatchObject({
      albums: [{ id: albumID }]
    });
    expect(fetcher).toHaveBeenCalledWith(
      `/api/v1/libraries/${libraryID}/albums?cursor=opaque+cursor%2F%2B%3D&limit=25`,
      expect.objectContaining({ cache: 'no-store', credentials: 'same-origin', signal: expect.any(AbortSignal) })
    );
    expect(vi.mocked(fetcher).mock.calls[0][1]?.headers).not.toEqual(
      expect.objectContaining({ 'X-Carlina-Album-Projection': '2' })
    );
  });

  it('negotiates v2 only when the capability is enabled', async () => {
    const page = albumPage();
    const fetcher: Fetcher = vi.fn(async () => json({ ...page, albums: [{ ...page.albums[0], cover: timelineItem() }] }));
    await expect(listAlbums(libraryID, '', 25, fetcher, undefined, true)).resolves.toMatchObject({ albums: [{ cover: { asset_id: assetID } }] });
    expect(vi.mocked(fetcher).mock.calls[0][1]?.headers).toEqual(
      expect.objectContaining({ 'X-Carlina-Album-Projection': '2' })
    );
  });

  it('negotiates only v2 covers while keeping absent/v1 album decoders strict', async () => {
    const payload = albumPage();
    const cover = timelineItem();
    expect(isAlbumPage(payload)).toBe(true);
    expect(isAlbumPageV2({ ...payload, albums: [{ ...payload.albums[0], cover }] })).toBe(true);
    expect(isAlbumPage({ ...payload, albums: [{ ...payload.albums[0], cover }] })).toBe(false);
    expect(isAlbumPageV2({ ...payload, albums: [{ ...payload.albums[0], cover: { ...cover, asset_id: 'not-an-id' } }] })).toBe(false);
    expect(isAlbumStatus({ ...status(), album: { ...status().album, cover } })).toBe(false);
    expect(isAlbumStatusV2({ ...status(), album: { ...status().album, cover } })).toBe(true);
    expect(isAlbumStatus({ ...status(), album: { ...status().album, cover }, history: [{ ...status().history[0], operation: 'set_cover' }] })).toBe(false);
    expect(isAlbumStatusV2({ ...status(), album: { ...status().album, cover }, history: [{ ...status().history[0], operation: 'set_cover' }] })).toBe(true);
  });

  it('sends the same exact projection negotiation on album status reads', async () => {
    const fetcher: Fetcher = vi.fn(async () => json(status()));
    await getAlbumStatus(albumID, fetcher);
    expect(vi.mocked(fetcher).mock.calls[0][1]).toEqual(expect.objectContaining({
      headers: expect.not.objectContaining({ 'X-Carlina-Album-Projection': '2' })
    }));
    vi.mocked(fetcher).mockClear();
    await getAlbumStatus(albumID, fetcher, undefined, true);
    expect(vi.mocked(fetcher).mock.calls[0][1]).toEqual(expect.objectContaining({
      headers: expect.objectContaining({ 'X-Carlina-Album-Projection': '2' })
    }));
  });

  it('uses the closed projection ladder and keeps caption fields out of v1/v2', async () => {
    const page = albumPage();
    const captionPage = { ...page, albums: [{ ...page.albums[0], cover: timelineItem() }] };
    const items = { ...itemPage(), album: { ...page.albums[0], cover: timelineItem() }, items: [{ ordinal: 1, item: timelineItem(), caption: 'At the lake' }] };
    const fetcher: Fetcher = vi.fn(async (input) => String(input).includes('/items') ? json(items) : json(captionPage));
    await listAlbums(libraryID, '', 25, fetcher, undefined, true, true);
    expect(vi.mocked(fetcher).mock.calls[0][1]?.headers).toEqual(expect.objectContaining({ 'X-Carlina-Album-Projection': '3' }));
    await getAlbumItems(albumID, '', 25, fetcher, undefined, true, true);
    expect(vi.mocked(fetcher).mock.calls[1][1]?.headers).toEqual(expect.objectContaining({ 'X-Carlina-Album-Projection': '3' }));
    expect(isAlbumPage(captionPage)).toBe(false);
    expect(isAlbumPageV2(captionPage)).toBe(true);
    expect(isAlbumPageV3(captionPage)).toBe(true);
    expect(isAlbumItemPage(items)).toBe(false);
    expect(isAlbumItemPageV2(items)).toBe(false);
    expect(isAlbumItemPageV3(items)).toBe(true);
  });

  it('sends exact caption command fences and validates caption-status privacy', async () => {
    const fetcher: Fetcher = vi.fn(async () => json(status()));
    await updateAlbum(albumID, {
      operation: 'set_caption', expected_generation: 7, expected_caption_generation: 2,
      asset_id: assetID, revision_id: revisionID, caption: 'At the lake'
    }, 'csrf-value', { fetcher, idempotencyKey: 'caption-once' });
    expect(vi.mocked(fetcher).mock.calls[0][1]?.body).toBe(JSON.stringify({
      operation: 'set_caption', expected_generation: 7, expected_caption_generation: 2,
      asset_id: assetID, revision_id: revisionID, caption: 'At the lake'
    }));
    const caption = {
      album_id: albumID, asset_id: assetID, generation: 2,
      caption: 'At the lake', caption_revision_id: revisionID,
      history: [{ revision_id: revisionID, generation: 2, operation: 'set_caption', caption: 'At the lake', created_at: createdAt, created_by: 'Curator' }]
    };
    const statusFetcher: Fetcher = vi.fn(async () => json(caption));
    await expect(getAlbumCaptionStatus(albumID, assetID, statusFetcher)).resolves.toMatchObject({ caption: 'At the lake' });
    expect(isAlbumStatusV3({ ...status(), history: [{ ...status().history[0], operation: 'set_caption' }], album: { ...status().album, cover: timelineItem() } })).toBe(true);
    expect(isAlbumStatusV3({ ...caption, source_path: '/private' })).toBe(false);
    expect(isMemberCaptionStatus({ ...caption, history: [{ ...caption.history[0], observed_revision_id: revisionID }] })).toBe(false);

    const oneThousandEmoji = '😀'.repeat(1000);
    const commandFetcher: Fetcher = vi.fn(async () => json(status()));
    await updateAlbum(albumID, {
      operation: 'set_caption', expected_generation: 7, expected_caption_generation: 2,
      asset_id: assetID, revision_id: revisionID, caption: oneThousandEmoji
    }, 'csrf-value', { fetcher: commandFetcher, idempotencyKey: 'caption-emoji-once' });
    expect(vi.mocked(commandFetcher).mock.calls[0][1]?.body).toContain(oneThousandEmoji);
    expect(isMemberCaptionStatus({ ...caption, caption: oneThousandEmoji })).toBe(true);
    expect(isMemberCaptionStatus({ ...caption, caption: `${oneThousandEmoji}😀` })).toBe(false);
    await expect(updateAlbum(albumID, {
      operation: 'set_caption', expected_generation: 7, expected_caption_generation: 2,
      asset_id: assetID, revision_id: revisionID, caption: `${oneThousandEmoji}😀`
    }, 'csrf-value', { fetcher: commandFetcher, idempotencyKey: 'caption-emoji-too-long' })).rejects.toMatchObject({ status: 400, code: 'invalid_album_input' });
    expect(commandFetcher).toHaveBeenCalledTimes(1);
  });

  it('sends exact move-member fences without exposing rank or pagination state', async () => {
    const fetcher: Fetcher = vi.fn(async () => json(status()));
    await updateAlbum(albumID, {
      operation: 'move_member', expected_generation: 7,
      asset_id: assetID, revision_id: revisionID, before_ordinal: 23
    }, 'csrf-value', { fetcher, idempotencyKey: 'move-before-once' });
    expect(vi.mocked(fetcher).mock.calls[0][1]?.body).toBe(JSON.stringify({
      operation: 'move_member', expected_generation: 7,
      asset_id: assetID, revision_id: revisionID, before_ordinal: 23
    }));
    await updateAlbum(albumID, {
      operation: 'move_member', expected_generation: 8,
      asset_id: assetID, revision_id: revisionID
    }, 'csrf-value', { fetcher, idempotencyKey: 'move-end-once' });
    expect(vi.mocked(fetcher).mock.calls[1][1]?.body).toBe(JSON.stringify({
      operation: 'move_member', expected_generation: 8,
      asset_id: assetID, revision_id: revisionID
    }));
    expect(String(vi.mocked(fetcher).mock.calls[1][1]?.body)).not.toContain('rank');
    expect(String(vi.mocked(fetcher).mock.calls[1][1]?.body)).not.toContain('order_generation');
  });

  it('accepts move-member history only in the negotiated v3 projection', () => {
    const move = { ...status().history[0], operation: 'move_member' as const, ordinal: 2 };
    const payload = { ...status(), album: { ...status().album, cover: timelineItem() }, history: [move] };
    expect(isAlbumStatus(payload)).toBe(false);
    expect(isAlbumStatusV2(payload)).toBe(false);
    expect(isAlbumStatusV3(payload)).toBe(true);
  });

  it('computes keyset-safe reorder targets and disables unknown boundaries', () => {
    const items = [1, 2, 3].map((ordinal) => ({ ordinal, item: timelineItem() }));
    expect(reorderBeforeOrdinal(items, 0, 'earlier', false)).toBeNull();
    expect(reorderBeforeOrdinal(items, 1, 'earlier', false)).toBe(1);
    expect(reorderBeforeOrdinal(items, 1, 'start', false)).toBe(1);
    expect(reorderBeforeOrdinal(items, 0, 'later', false)).toBe(3);
    expect(reorderBeforeOrdinal(items, 1, 'later', false)).toBeUndefined();
    expect(reorderBeforeOrdinal(items, 1, 'later', true)).toBeNull();
    expect(reorderBeforeOrdinal(items, 2, 'later', false)).toBeNull();
    expect(reorderBeforeOrdinal(items, 2, 'end', false)).toBeNull();
    expect(reorderBeforeOrdinal(items, 2, 'end', true)).toBeUndefined();
    expect(reorderBeforeOrdinal(items, 0, 'end', true)).toBeUndefined();
  });

  it('sends a fenced create command with CSRF and a mandatory idempotency key', async () => {
    const fetcher: Fetcher = vi.fn(async () => json(status()));
    await createAlbum(libraryID, 'Summer 2026', 'csrf-value', {
      idempotencyKey: 'album-create-once',
      fetcher
    });
    const [, init] = vi.mocked(fetcher).mock.calls[0];
    expect(init).toEqual(expect.objectContaining({
      method: 'POST',
      cache: 'no-store',
      body: JSON.stringify({ operation: 'create', expected_generation: 0, name: 'Summer 2026' })
    }));
    expect(init?.headers).toEqual(expect.objectContaining({
      'X-CSRF-Token': 'csrf-value',
      'Idempotency-Key': 'album-create-once'
    }));
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).not.toContain('csrf-value');
  });

  it('sends current album generation and asset revision fences for membership changes', async () => {
    const fetcher: Fetcher = vi.fn(async () => json(status()));
    await updateAlbum(albumID, {
      operation: 'add', expected_generation: 7, asset_id: assetID, revision_id: revisionID
    }, 'csrf-value', { idempotencyKey: 'membership-once', fetcher });
    const [, init] = vi.mocked(fetcher).mock.calls[0];
    expect(init?.body).toBe(JSON.stringify({
      operation: 'add', expected_generation: 7, asset_id: assetID, revision_id: revisionID
    }));
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(`/api/v1/albums/${albumID}/commands`);
    expect(String(init?.body)).not.toContain('library_id');
  });

  it('uses exact current revision fences for cover commands', async () => {
    const fetcher: Fetcher = vi.fn(async () => json(status()));
    await updateAlbum(albumID, {
      operation: 'set_cover', expected_generation: 7, asset_id: assetID, revision_id: revisionID
    }, 'csrf-value', { idempotencyKey: 'cover-once', fetcher });
    expect(vi.mocked(fetcher).mock.calls[0][1]?.body).toBe(JSON.stringify({
      operation: 'set_cover', expected_generation: 7, asset_id: assetID, revision_id: revisionID
    }));
    await updateAlbum(albumID, {
      operation: 'clear_cover', expected_generation: 8
    }, 'csrf-value', { idempotencyKey: 'cover-clear-once', fetcher });
    expect(vi.mocked(fetcher).mock.calls[1][1]?.body).toBe(JSON.stringify({
      operation: 'clear_cover', expected_generation: 8
    }));
  });

  it('rejects extra/private projection fields and malformed timeline items', () => {
    const page = albumPage();
    expect(isAlbumPage(page)).toBe(true);
    expect(isAlbumPage({ ...page, albums: [{ ...page.albums[0], source_path: '/private' }] })).toBe(false);
    expect(isAlbumStatus({ ...status(), raw_metadata: {} })).toBe(false);
    expect(isAlbumStatus({ ...status(), history: [{ ...status().history[0], asset_id: assetID }] })).toBe(false);
    expect(isAlbumItemPage({ ...itemPage(), items: [{ ordinal: 1, item: { ...timelineItem(), raw_metadata: {} } }] })).toBe(false);
    expect(isAlbumStatus({ ...status(), album: { ...status().album, generation: 1.2 } })).toBe(false);
  });

  it('preserves append pagination and aborts stale requests', async () => {
    const abort = new AbortController();
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      await new Promise((resolve) => setTimeout(resolve, 5));
      if (init?.signal?.aborted) throw new DOMException('aborted', 'AbortError');
      return json(itemPage('opaque-next'));
    });
    const request = getAlbumItems(albumID, '', 2, fetcher, abort.signal);
    abort.abort();
    await expect(request).rejects.toMatchObject({ name: 'AbortError' });
  });
});

function albumPage(next_cursor?: string) {
  return {
    albums: [album()],
    library_generation: 3,
    ...(next_cursor ? { next_cursor } : {})
  };
}

function album() {
  return {
    id: albumID,
    library_id: libraryID,
    name: 'Summer 2026',
    generation: 1,
    head_revision_id: revisionID,
    next_ordinal: 1,
    created_at: createdAt
  };
}

function status(): AlbumStatus {
  return {
    album: album(),
    library_generation: 3,
    history: [{
      revision_id: revisionID,
      generation: 1,
      operation: 'create',
      name: 'Summer 2026',
      created_at: createdAt,
      created_by: '00000000-0000-4000-8000-000000000005'
    }]
  };
}

function itemPage(next_cursor?: string) {
  return {
    album: album(),
    items: [{ ordinal: 1, item: timelineItem() }],
    ...(next_cursor ? { next_cursor } : {})
  };
}

function timelineItem() {
  return {
    asset_id: assetID,
    revision_id: revisionID,
    library_id: libraryID,
    library_name: 'Photos',
    filename: 'summer.jpg',
    width: 1200,
    height: 800,
    created_at: createdAt,
    date_basis: 'import' as const,
    focal_x: 0.5,
    focal_y: 0.5,
    derivatives: []
  };
}

function json(payload: unknown): Response {
  return new Response(JSON.stringify(payload), { status: 200, headers: { 'Content-Type': 'application/json' } });
}
