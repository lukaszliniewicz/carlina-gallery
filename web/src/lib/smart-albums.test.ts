import { describe, expect, it, vi } from 'vitest';

import type { Fetcher } from './auth';
import {
  createSmartAlbum,
  getSmartAlbumItems,
  getSmartAlbumStatus,
  isSmartAlbumExpression,
  isSmartAlbumItemPage,
  isSmartAlbumPage,
  isSmartAlbumStatus,
  listSmartAlbums,
  smartAlbumCanRestore,
  smartAlbumDefinitionChanges,
  smartAlbumExpressionIsMeaningful,
  smartAlbumExpressionFromCatalogValues,
  smartAlbumExpressionSummary,
  smartAlbumRequestIsCurrent,
  updateSmartAlbum,
  type SmartAlbumExpression
} from './smart-albums';

const libraryID = '00000000-0000-4000-8000-000000000001';
const smartAlbumID = '00000000-0000-4000-8000-000000000002';
const revisionID = '00000000-0000-4000-8000-000000000003';
const assetID = '00000000-0000-4000-8000-000000000004';
const createdAt = '2026-08-20T10:00:00Z';

describe('smart album API client', () => {
  it('uses the library list route and hydrates omitted empty expression slices', async () => {
    const fetcher: Fetcher = vi.fn(async () => json({ albums: [album({ expression: { sort: 'capture_newest' } })], library_generation: 4 }));
    const page = await listSmartAlbums(libraryID, '', 25, fetcher);
    expect(page.albums[0].expression).toMatchObject({ filename_terms: [], exact_tag_node_ids: [], tag_branch_node_ids: [], sort: 'capture_newest' });
    expect(fetcher).toHaveBeenCalledWith(
      `/api/v1/libraries/${libraryID}/smart-albums?limit=25`,
      expect.objectContaining({ cache: 'no-store', credentials: 'same-origin', signal: expect.any(AbortSignal) })
    );
  });

  it('keeps status and item projections strict and never accepts private fields', async () => {
    const fetcher: Fetcher = vi.fn(async (input) => {
      const route = String(input);
      if (route.endsWith('/items?limit=25')) return json({ album: album(), items: [timelineItem()] });
      return json({ album: album(), library_generation: 4, history: [history()] });
    });
    await expect(getSmartAlbumStatus(smartAlbumID, fetcher)).resolves.toMatchObject({ album: { id: smartAlbumID } });
    await expect(getSmartAlbumItems(smartAlbumID, '', 25, fetcher)).resolves.toMatchObject({ items: [{ asset_id: assetID }] });
    expect(isSmartAlbumStatus({ ...status(), source_path: '/private' })).toBe(false);
    expect(isSmartAlbumPage({ albums: [album()], library_generation: 1, raw_metadata: {} })).toBe(false);
    expect(isSmartAlbumItemPage({ album: album(), items: [{ ...timelineItem(), raw_metadata: {} }] })).toBe(false);
  });

  it('loads archived results through the same safe ItemPage projection', async () => {
    const fetcher: Fetcher = vi.fn(async () => json({ album: album({ archived: true }), items: [timelineItem()] }));
    await expect(getSmartAlbumItems(smartAlbumID, '', 25, fetcher)).resolves.toMatchObject({ album: { archived: true }, items: [{ asset_id: assetID }] });
  });

  it('accepts Go RFC3339 UTC response timestamps and canonicalizes them for the browser', async () => {
    const payload = status();
    payload.album.expression = { ...meaningfulExpression(), capture_after: '2026-08-01T00:00:00Z', capture_before: '2026-09-01T00:00:00Z' };
    payload.history[0].expression = payload.album.expression;
    const fetcher: Fetcher = vi.fn(async () => json(payload));
    await expect(getSmartAlbumStatus(smartAlbumID, fetcher)).resolves.toMatchObject({
      album: { expression: { capture_after: '2026-08-01T00:00:00.000Z', capture_before: '2026-09-01T00:00:00.000Z' } }
    });
    expect(isSmartAlbumExpression({ ...meaningfulExpression(), capture_after: '2026-08-01T00:00:00+02:00' })).toBe(false);
    expect(isSmartAlbumExpression({ ...meaningfulExpression(), capture_after: '2026-08-01T00:00:00.123456Z' })).toBe(false);
  });

  it('sends exact CSRF/idempotency and generation-fenced command shapes', async () => {
    const fetcher: Fetcher = vi.fn(async () => json(status()));
    const expression = meaningfulExpression();
    await createSmartAlbum(libraryID, 'Trips', expression, 'csrf-value', { fetcher, idempotencyKey: 'smart-create-once' });
    expect(fetcher).toHaveBeenCalledWith(
      `/api/v1/libraries/${libraryID}/smart-albums/commands`,
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ operation: 'create', expected_generation: 0, name: 'Trips', expression }),
        headers: expect.objectContaining({ 'X-CSRF-Token': 'csrf-value', 'Idempotency-Key': 'smart-create-once' })
      })
    );
    await updateSmartAlbum(smartAlbumID, { operation: 'update_expression', expected_generation: 1, expression }, 'csrf-value', { fetcher, idempotencyKey: 'smart-update-once' });
    expect(vi.mocked(fetcher).mock.calls[1][1]?.body).toBe(JSON.stringify({ operation: 'update_expression', expected_generation: 1, expression }));
    await updateSmartAlbum(smartAlbumID, { operation: 'restore_expression', expected_generation: 2, restore_revision_id: revisionID }, 'csrf-value', { fetcher, idempotencyKey: 'smart-restore-once' });
    expect(vi.mocked(fetcher).mock.calls[2][1]?.body).toBe(JSON.stringify({ operation: 'restore_expression', expected_generation: 2, restore_revision_id: revisionID }));
    expect(String(vi.mocked(fetcher).mock.calls[0][1]?.body)).not.toContain('favorite');
    expect(String(vi.mocked(fetcher).mock.calls[0][1]?.body)).not.toContain('rating');
  });

  it('rejects empty/default definitions while allowing an explicit non-default sort', () => {
    const empty = { filename_terms: [], exact_tag_node_ids: [], tag_branch_node_ids: [], sort: 'capture_newest' } as SmartAlbumExpression;
    expect(smartAlbumExpressionIsMeaningful(empty)).toBe(false);
    expect(smartAlbumExpressionIsMeaningful({ ...empty, sort: 'filename_ascending' })).toBe(true);
    expect(isSmartAlbumExpression({ ...empty, extra: true })).toBe(false);
    expect(smartAlbumExpressionSummary({ ...empty, static_album_id: smartAlbumID }, 'Trips')).not.toContain(smartAlbumID);
    expect(isSmartAlbumExpression({ ...empty, filename_terms: ['family photos'] })).toBe(false);
    expect(isSmartAlbumExpression({ ...empty, filename_terms: ['"family photos"'] })).toBe(false);
  });

  it('canonicalizes terms and exact-over-branch tag predicates before a write', () => {
    const result = smartAlbumExpressionFromCatalogValues({
      filename_terms: ['Zoo', 'alpha', 'Zoo'],
      exact_tag_node_ids: ['BBBBBBBB-BBBB-4BBB-8BBB-BBBBBBBBBBBB'],
      tag_branch_node_ids: ['bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb', 'AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA'],
      sort: 'filename_ascending'
    });
    expect(result).toEqual({
      filename_terms: ['alpha', 'zoo'],
      exact_tag_node_ids: ['bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb'],
      tag_branch_node_ids: ['aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa'],
      sort: 'filename_ascending'
    });
  });

  it('suppresses semantic no-op edits and permits exact restore only for a different snapshot', () => {
    const current = album();
    const sameCaseDifferentOrder = { ...meaningfulExpression(), filename_terms: ['MOUNTAIN'] };
    expect(smartAlbumDefinitionChanges(current, current.name, sameCaseDifferentOrder)).toEqual({ nameChanged: false, expressionChanged: false, changed: false });
    expect(smartAlbumDefinitionChanges(current, 'Renamed', sameCaseDifferentOrder)).toEqual({ nameChanged: true, expressionChanged: false, changed: true });
    expect(smartAlbumCanRestore(current, { ...history(), operation: 'rename', revision_id: '00000000-0000-4000-8000-000000000005' })).toBe(false);
    expect(smartAlbumCanRestore(current, { ...history(), operation: 'update_expression', revision_id: '00000000-0000-4000-8000-000000000005', expression: { ...meaningfulExpression(), sort: 'filename_ascending' } })).toBe(true);
    expect(smartAlbumCanRestore(current, { ...history(), operation: 'update_expression', revision_id: revisionID, expression: { ...meaningfulExpression(), sort: 'filename_ascending' } })).toBe(false);
  });

  it('rejects late list, status, and item responses across generation, library, and selection fences', () => {
    expect(smartAlbumRequestIsCurrent({ generation: 1, libraryID }, { generation: 2, libraryID })).toBe(false);
    expect(smartAlbumRequestIsCurrent({ generation: 2, libraryID }, { generation: 2, libraryID }, true)).toBe(false);
    expect(smartAlbumRequestIsCurrent({ generation: 2, libraryID, smartAlbumID }, { generation: 2, libraryID, smartAlbumID: '00000000-0000-4000-8000-000000000005' })).toBe(false);
    expect(smartAlbumRequestIsCurrent({ generation: 2, libraryID, smartAlbumID }, { generation: 2, libraryID })).toBe(false);
    expect(smartAlbumRequestIsCurrent({ generation: 3, libraryID: libraryID.toUpperCase(), smartAlbumID }, { generation: 3, libraryID, smartAlbumID })).toBe(true);
  });
});

function meaningfulExpression(): SmartAlbumExpression {
  return {
    filename_terms: ['mountain'],
    capture_after: '2026-08-01T00:00:00.000Z',
    exact_tag_node_ids: [],
    tag_branch_node_ids: [],
    sort: 'capture_newest'
  };
}

function album(overrides: Record<string, unknown> = {}) {
  return {
    id: smartAlbumID,
    library_id: libraryID,
    name: 'Trips',
    generation: 1,
    head_revision_id: revisionID,
    created_at: createdAt,
    expression: meaningfulExpression(),
    ...overrides
  };
}

function status() {
  return { album: album(), library_generation: 4, history: [history()] };
}

function history() {
  return { revision_id: revisionID, generation: 1, operation: 'create', name: 'Trips', expression: meaningfulExpression(), created_at: createdAt, created_by: 'Curator' };
}

function timelineItem() {
  return {
    asset_id: assetID,
    revision_id: revisionID,
    library_id: libraryID,
    library_name: 'Photos',
    filename: 'mountain.jpg',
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
