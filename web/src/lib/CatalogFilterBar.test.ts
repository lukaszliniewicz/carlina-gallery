import { describe, expect, it } from 'vitest';

import { isCatalogFilterActive, normalizeCatalogFilter, parseCatalogURLState, serializeCatalogURLState } from './catalog-query';

describe('catalog tag filter state', () => {
  it('keeps tag predicates active and safe across the shared URL state', () => {
    const nodeID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
    expect(isCatalogFilterActive({ tagIDs: [nodeID] })).toBe(true);
    expect(normalizeCatalogFilter({ tagIDs: [nodeID], tagBranchIDs: [nodeID] })).toEqual({
      filter: { tagIDs: [nodeID] },
      terms: []
    });
    const restored = parseCatalogURLState(serializeCatalogURLState({ view: 'folders', filter: { tagIDs: [nodeID] } }));
    expect(restored.state).toEqual({ view: 'folders', filter: { tagIDs: [nodeID] } });
    expect(restored.canonical).toBe(true);
  });
});
