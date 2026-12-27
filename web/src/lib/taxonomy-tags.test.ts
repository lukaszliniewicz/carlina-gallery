import { describe, expect, it, vi } from 'vitest';

import {
  getTaxonomy,
  getUserTags,
  isTaxonomyCommand,
  taxonomyDisplayPath,
  isTaxonomyStatus,
  isUserTagStatus,
  updateUserTags,
  type Fetcher
} from './taxonomy-tags';

const ids = ['00000000-0000-4000-8000-000000000001', '00000000-0000-4000-8000-000000000002', '00000000-0000-4000-8000-000000000003', '00000000-0000-4000-8000-000000000004', '00000000-0000-4000-8000-000000000005', '00000000-0000-4000-8000-000000000006'];
const libraryID = ids[0];
const assetID = ids[1];
const revisionID = ids[2];

const taxonomy = {
  library_id: libraryID,
  generation: 1,
  version_id: ids[3],
  nodes: [
    ['media', null, 'single'], ['subject', null, 'multiple'], ['scene', null, 'multiple'], ['activity', null, 'multiple'], ['form', null, 'multiple'], ['photograph', ids[4], 'single']
  ].map(([slug, parent_id, cardinality], index) => ({ id: ids[index], parent_id, label: String(slug), slug: String(slug), cardinality, deprecated: false })),
  history: [{ version_id: ids[3], generation: 1, operation: 'create', created_at: '2026-08-20T10:00:00Z', created_by: 'Library owner' }]
};

const tags = {
  asset_id: assetID,
  revision_id: revisionID,
  library_id: libraryID,
  generation: 2,
  taxonomy_generation: 1,
  taxonomy_version_id: ids[3],
  tags: [{ node_id: ids[5], label: 'Photograph', slug: 'photograph', path: 'Media / Photograph', ancestors: [{ id: ids[0], parent_id: null, label: 'Media', slug: 'media', cardinality: 'single', deprecated: false }], deprecated: false }],
  history: [{ revision_id: revisionID, generation: 1, operation: 'set', node_ids: [ids[5]], created_at: '2026-08-20T10:00:00Z', created_by: 'Reviewer' }]
};

function response(payload: unknown, status = 200) { return new Response(JSON.stringify(payload), { status, headers: { 'Content-Type': 'application/json' } }); }

describe('taxonomy and user-tag client', () => {
  it('strictly validates bounded safe DTOs and rejects private/unknown fields', () => {
    expect(isTaxonomyStatus({ ...taxonomy, history: [{ ...taxonomy.history[0], operation: 'seed' }] }, libraryID)).toBe(true);
    const wireTaxonomy = { ...taxonomy, nodes: taxonomy.nodes.map((node) => ({
      id: node.id, ...(node.parent_id === null ? {} : { parent_id: node.parent_id }), label: node.label, slug: node.slug, cardinality: node.cardinality
    })) };
    expect(isTaxonomyStatus(wireTaxonomy, libraryID)).toBe(true);
    expect(isTaxonomyStatus({ ...taxonomy, private_path: '/srv/photos' }, libraryID)).toBe(false);
    expect(isTaxonomyStatus({ ...taxonomy, nodes: taxonomy.nodes.map((node, index) => index === 0 ? { ...node, extra: 'bad' } : node) }, libraryID)).toBe(false);
    const deprecatedDuplicate = { id: '00000000-0000-4000-8000-000000000007', parent_id: ids[4], label: 'Old photograph', slug: 'photograph', cardinality: 'single', deprecated: true };
    expect(isTaxonomyStatus({ ...taxonomy, nodes: [...taxonomy.nodes, deprecatedDuplicate] }, libraryID)).toBe(true);
    expect(isTaxonomyStatus({ ...taxonomy, nodes: [...taxonomy.nodes, { ...deprecatedDuplicate, deprecated: false }] }, libraryID)).toBe(false);
    expect(isUserTagStatus(tags, assetID)).toBe(true);
    expect(isUserTagStatus({ ...tags, tags: [{ ...tags.tags[0], deprecated: undefined }] }, assetID)).toBe(true);
    expect(isUserTagStatus({ ...tags, tags: [{ ...tags.tags[0], raw_metadata: {} }] }, assetID)).toBe(false);
    expect(isUserTagStatus({ ...tags, history: [{ ...tags.history[0], created_by: '/srv/private' }] }, assetID)).toBe(true);
    expect(isUserTagStatus({ ...tags, taxonomy_generation: 0 }, assetID)).toBe(false);
  });

  it('rejects taxonomy cycles and unsafe command shapes', () => {
    const cyclic = { ...taxonomy, nodes: taxonomy.nodes.map((node, index) => index === 5 ? { ...node, parent_id: node.id } : node) };
    expect(isTaxonomyStatus(cyclic, libraryID)).toBe(false);
    expect(isTaxonomyCommand({ operation: 'rename', expected_generation: 1, node_id: ids[5], label: 'x', slug: 'x', private_path: '/bad' })).toBe(false);
    expect(isTaxonomyCommand({ operation: 'create', expected_generation: 1, parent_id: ids[4], label: 'x', slug: 'X', cardinality: 'multiple' })).toBe(false);
  });

  it('derives bounded label paths without exposing taxonomy IDs', () => {
    const nodes = [
      { id: ids[0], parent_id: null, label: 'Scene', slug: 'scene', cardinality: 'multiple' as const },
      { id: ids[1], parent_id: null, label: 'Visual', slug: 'visual', cardinality: 'multiple' as const },
      { id: ids[2], parent_id: ids[0], label: 'Night', slug: 'night', cardinality: 'multiple' as const },
      { id: ids[3], parent_id: ids[1], label: 'Night', slug: 'night', cardinality: 'multiple' as const }
    ];
    expect(taxonomyDisplayPath(nodes[2], nodes)).toBe('Scene / Night');
    expect(taxonomyDisplayPath(nodes[3], nodes)).toBe('Visual / Night');
    expect(taxonomyDisplayPath('not-a-node', nodes)).toBe('Unavailable tag filter');
    expect(taxonomyDisplayPath({ ...nodes[2], label: '/srv/photos' }, nodes)).toBe('Unavailable tag filter');
    expect(taxonomyDisplayPath({ ...nodes[2], label: ids[0] }, nodes)).toBe('Unavailable tag filter');
    expect(taxonomyDisplayPath(nodes[2], nodes)).not.toContain(ids[0]);
  });

  it('uses same-origin no-store reads and fenced idempotent mutations', async () => {
    const fetcher: Fetcher = vi.fn(async (input, _init) => String(input).endsWith('/user-tags') ? response(tags) : response(taxonomy));
    await expect(getTaxonomy(libraryID, fetcher)).resolves.toEqual(taxonomy);
    await expect(getUserTags(assetID, fetcher)).resolves.toEqual(tags);
    await updateUserTags(assetID, { revision_id: revisionID, expected_generation: 2, expected_taxonomy_generation: 1, operation: 'set', node_ids: [] }, 'csrf', fetcher, undefined, '00000000-0000-4000-8000-000000000099');
    expect(fetcher).toHaveBeenNthCalledWith(1, `/api/v1/libraries/${libraryID}/taxonomy`, expect.objectContaining({ credentials: 'same-origin', cache: 'no-store' }));
    const [, init] = vi.mocked(fetcher).mock.calls[2];
    expect(init).toEqual(expect.objectContaining({ method: 'PUT', credentials: 'same-origin', cache: 'no-store', headers: expect.objectContaining({ 'X-CSRF-Token': 'csrf', 'Idempotency-Key': '00000000-0000-4000-8000-000000000099' }), body: JSON.stringify({ revision_id: revisionID, expected_generation: 2, expected_taxonomy_generation: 1, operation: 'set', node_ids: [] }) }));
  });
});
