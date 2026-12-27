import { describe, expect, it, vi } from 'vitest';

import {
  DEFAULT_CATALOG_SORT,
  MAX_EXPRESSION_ENCODED_BYTES,
  catalogFilterFromInput,
  decodeCatalogExpression,
  encodeCatalogExpression,
  encodeCatalogSelector,
  normalizeCatalogExpression,
  normalizeCatalogFilter,
  normalizeCatalogSelector,
  normalizeFilenameQuery,
  normalizeAlbumID,
  parseCatalogURLState,
  serializeCatalogURLState
} from './catalog-query';

const booleanExpression = {
  version: 1 as const,
  root: {
    anyOf: [
      { filenameTerms: ['summer lake'], captureAfter: '2026-02-03T00:00:00.000Z', tagIDs: ['00000000-0000-4000-8000-000000000001'] },
      { filenameTerms: ['forest'], captureBefore: '2026-03-01T00:00:00.000Z', tagBranchIDs: ['00000000-0000-4000-8000-000000000002'] }
    ]
  }
};

function encodeRawExpressionJSON(json: string): string {
  const bytes = new TextEncoder().encode(json);
  let binary = '';
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary).replace(/\+/gu, '-').replace(/\//gu, '_').replace(/=+$/u, '');
}

describe('current generated-tag filters', () => {
  const node = '00000000-0000-4000-8000-000000000101';
  const branch = '00000000-0000-4000-8000-000000000102';
  it('keeps human and generated lanes distinct while normalizing within each lane', () => {
    expect(normalizeCatalogFilter({ tagIDs: [node], analysisTagIDs: [node, node], analysisTagBranchIDs: [node, branch] })).toEqual({
      filter: { tagIDs: [node], analysisTagIDs: [node], analysisTagBranchIDs: [branch] }, terms: []
    });
    expect(normalizeCatalogFilter({ analysisTagIDs: [node], expression: booleanExpression })).toHaveProperty('error');
    expect(normalizeCatalogFilter({ analysisTagIDs: ['not-a-tag'] })).toHaveProperty('error');
  });
  it('uses selector9 only for the new lane and preserves the Go canonical field order', () => {
    const result = normalizeCatalogSelector({ q: 'photo', analysisTagIDs: [node] });
    expect(result).not.toHaveProperty('error');
    if ('error' in result) return;
    expect(result.canonicalJSON).toBe(`{"version":9,"scalar":{"filename_terms":["photo"],"analysis_tag_ids":["${node}"]},"sort":"capture_newest"}`);
    expect(normalizeCatalogSelector({ text: 'garden', analysisTagBranchIDs: [branch] })).toMatchObject({ selector: { version: 9 } });
    expect(normalizeCatalogSelector({ text: 'garden' })).toMatchObject({ selector: { version: 8 } });
    expect(normalizeCatalogSelector({ q: 'photo' })).toMatchObject({ selector: { version: 7 } });
  });
  it('enforces eight predicates across both sources, counting the same node in each source separately', () => {
    const nodes = Array.from({ length: 8 }, (_, n) => `00000000-0000-4000-8000-${String(n + 1).padStart(12, '0')}`);
    expect(normalizeCatalogFilter({ tagIDs: nodes, analysisTagIDs: [nodes[0]] })).toHaveProperty('error');
    expect(normalizeCatalogFilter({ tagIDs: nodes.slice(0, 4), analysisTagBranchIDs: nodes.slice(4) })).not.toHaveProperty('error');
  });
  it('preserves new predicates through URL state and the refine form', () => {
    const state = { view: 'folders' as const, filter: { tagIDs: [node], analysisTagIDs: [node], analysisTagBranchIDs: [branch] } };
    expect(parseCatalogURLState(serializeCatalogURLState(state)).state).toEqual(state);
    expect(catalogFilterFromInput({ analysisTagIDs: [node], analysisTagBranchIDs: [branch] })).toMatchObject({ filter: { analysisTagIDs: [node], analysisTagBranchIDs: [branch] } });
  });
});

function decodeRawExpressionJSON(encoded: string): string {
  const padded = encoded.replace(/-/gu, '+').replace(/_/gu, '/') + '='.repeat((4 - encoded.length % 4) % 4);
  const binary = atob(padded);
  return new TextDecoder().decode(Uint8Array.from(binary, (character) => character.charCodeAt(0)));
}

function sizedExpression(extraASCII: number) {
  let remaining = extraASCII;
  const specialPrefix = '<>&'.repeat(13);
  return {
    version: 1 as const,
    root: {
      anyOf: Array.from({ length: 4 }, (_, clauseIndex) => ({
        filenameTerms: Array.from({ length: 4 }, () => {
          const extension = Math.min(23, remaining);
          remaining -= extension;
          return `${specialPrefix}${String.fromCharCode(97 + clauseIndex)}${'x'.repeat(extension)}`;
        })
      }))
    }
  };
}

describe('published photo text filter', () => {
  it('normalizes literal text independently of the filename-only query', () => {
    expect(normalizeCatalogFilter({ text: '  Cafe\u0301 "market square" ', q: 'IMG_123' })).toEqual({
      filter: { text: 'Café "market square"', q: 'IMG_123' },
      terms: ['IMG_123'], textTerms: ['Café', 'market square']
    });
    expect(normalizeCatalogFilter({ text: '*wildcard*' })).toHaveProperty('error');
    expect(normalizeCatalogFilter({ text: 'ab' })).toHaveProperty('error');
    expect(normalizeCatalogFilter({ text: 'garden', expression: booleanExpression })).toHaveProperty('error');
  });

  it('uses selector8 only for the new text leaf and preserves Go scalar key order', () => {
    const result = normalizeCatalogSelector({ text: 'garden', q: 'photo', sort: 'filename_ascending' });
    expect(result).not.toHaveProperty('error');
    if ('error' in result) return;
    expect(result.canonicalJSON).toBe('{"version":8,"scalar":{"text_terms":["garden"],"filename_terms":["photo"]},"sort":"filename_ascending"}');
    expect(normalizeCatalogSelector({ q: 'photo' })).toMatchObject({ selector: { version: 7, scalar: { filename_terms: ['photo'] } } });
    expect(normalizeCatalogSelector({ text: '   ' })).toMatchObject({ selector: { version: 7, scalar: {} } });
  });

  it('roundtrips text and filename filters separately, discarding ambiguous duplicate text', () => {
    const state = { view: 'timeline' as const, filter: { text: '"market square"', q: 'photo' } };
    expect(parseCatalogURLState(serializeCatalogURLState(state)).state).toEqual(state);
    expect(parseCatalogURLState('?view=timeline&text=garden&text=forest&q=photo').state.filter).toEqual({ q: 'photo' });
    expect(parseCatalogURLState(`?view=timeline&text=garden&expr=${encodeCatalogExpression(booleanExpression)}`).state.filter).not.toHaveProperty('expression');
  });
});

describe('catalog-filter-v6 normalization', () => {
  it('canonicalizes whitespace and NFC-equivalent terms while preserving literal punctuation', () => {
    expect(normalizeFilenameQuery('  Cafe\u0301   lake_%  ')).toEqual({
      q: 'Café lake_%',
      terms: ['Café', 'lake_%']
    });
  });

  it('enforces bounded terms, Unicode code points, controls, and literal-only syntax', () => {
    expect(normalizeFilenameQuery('ab')).toHaveProperty('error');
    expect(normalizeFilenameQuery('one two three four five')).toHaveProperty('error');
    expect(normalizeFilenameQuery('mountain "lake"')).toEqual({ q: 'mountain "lake"', terms: ['mountain', 'lake'] });
    expect(normalizeFilenameQuery('mountain/lake')).toHaveProperty('error');
    expect(normalizeFilenameQuery('mountain\\lake')).toHaveProperty('error');
    expect(normalizeFilenameQuery('mountain[abc]')).toHaveProperty('error');
    expect(normalizeFilenameQuery('mountain\n lake')).toHaveProperty('error');
    expect(normalizeFilenameQuery('湖 湖')).toHaveProperty('error');
    expect(normalizeFilenameQuery('湖泊')).toHaveProperty('error');
    expect(normalizeFilenameQuery('aaa bbb')).toEqual({ q: 'aaa bbb', terms: ['aaa', 'bbb'] });
    expect(normalizeFilenameQuery('😀'.repeat(64))).toEqual({ q: '😀'.repeat(64), terms: ['😀'.repeat(64)] });
  });

  it('canonicalizes bounded quoted filename phrases for catalog-filter-v6', () => {
    expect(normalizeFilenameQuery('  Cafe\u0301   "family   lake"  ')).toEqual({
      q: 'Café "family lake"',
      terms: ['Café', 'family lake']
    });
    expect(normalizeFilenameQuery('"lake, 2026"')).toEqual({ q: '"lake, 2026"', terms: ['lake, 2026'] });
    expect(normalizeFilenameQuery('"open"lake')).toHaveProperty('error');
    expect(normalizeFilenameQuery('"unterminated')).toHaveProperty('error');
    expect(normalizeFilenameQuery('"a/b c"')).toHaveProperty('error');
    expect(normalizeFilenameQuery('"a\\b c"')).toHaveProperty('error');
  });

  it('converts local inputs to an inclusive/exclusive UTC half-open range', () => {
    expect(catalogFilterFromInput({
      q: 'mountain',
      captureAfter: '2026-02-03T04:05',
      captureBefore: '2026-02-04T04:05',
      sort: DEFAULT_CATALOG_SORT
    })).toMatchObject({
      filter: {
        q: 'mountain',
        captureAfter: new Date(2026, 1, 3, 4, 5).toISOString(),
        captureBefore: new Date(2026, 1, 4, 4, 5).toISOString()
      }
    });
    expect(catalogFilterFromInput({ captureAfter: '2026-02-04T04:05', captureBefore: '2026-02-03T04:05' })).toEqual({
      error: 'Captured Before must be later than Captured From.'
    });
  });

  it('rejects impossible and non-UTC URL instants', () => {
    expect(normalizeCatalogFilter({ captureAfter: '2026-02-31T04:05:00Z' })).toHaveProperty('error');
    expect(normalizeCatalogFilter({ captureAfter: '2026-02-03T04:05:00+01:00' })).toHaveProperty('error');
    // Scalar catalog-filter-v6 URLs retain their millisecond-normalized form.
    expect(normalizeCatalogFilter({ captureAfter: '2026-02-03T04:05:00Z' })).toEqual({
      filter: { captureAfter: '2026-02-03T04:05:00.000Z' },
      terms: []
    });
  });
});

describe('catalog-filter-v7 Boolean expression boundary', () => {
  const lake = '00000000-0000-4000-8000-000000000001';
  const forest = '00000000-0000-4000-8000-000000000002';
  const expression = booleanExpression;

  it('canonicalizes clauses, filename terms, and tag IDs without readable labels', () => {
    const normalized = normalizeCatalogExpression({
      version: 1,
      root: {
        anyOf: [
          { tagIDs: [lake.toUpperCase(), lake], filenameTerms: ['forest', 'summer lake'] },
          { filenameTerms: ['forest'], captureBefore: '2026-03-01T00:00:00Z', tagBranchIDs: [forest] },
          { filenameTerms: ['summer lake'], captureAfter: '2026-02-03T00:00:00Z', tagIDs: [lake] }
        ]
      }
    });
    expect(normalized).toEqual({
      version: 1,
      root: {
        anyOf: [
          { filenameTerms: ['forest', 'summer lake'], tagIDs: [lake] },
          { filenameTerms: ['forest'], captureBefore: '2026-03-01T00:00:00Z', tagBranchIDs: [forest] },
          { filenameTerms: ['summer lake'], captureAfter: '2026-02-03T00:00:00Z', tagIDs: [lake] }
        ]
      }
    });
  });

  it('is canonical-equivalent under clause order and encodes deterministic raw base64url JSON', () => {
    const normalized = normalizeCatalogExpression(expression);
    expect(normalized).not.toHaveProperty('error');
    const encoded = encodeCatalogExpression(expression);
    expect(encoded).not.toMatch(/[+/=]/u);
    expect(decodeCatalogExpression(encoded)).toEqual(normalized);
    expect(encodeCatalogExpression({ ...expression, root: { anyOf: [...expression.root.anyOf].reverse() } })).toBe(encoded);
    const wireJSON = atob(encoded.replace(/-/gu, '+').replace(/_/gu, '/') + '='.repeat((4 - encoded.length % 4) % 4));
    expect(wireJSON).toMatch(/^\{"version":1,"root":\{"any_of":/u);
  });

  it('sorts clauses by UTF-8 bytes like Go rather than UTF-16 code units', () => {
    const expression = {
      version: 1 as const,
      root: {
        anyOf: [
          { filenameTerms: ['😀aa'] },
          { filenameTerms: ['\uE000aa'] }
        ]
      }
    };
    const wireJSON = '{"version":1,"root":{"any_of":[{"filename_terms":["\uE000aa"]},{"filename_terms":["😀aa"]}]}}';
    const golden = 'eyJ2ZXJzaW9uIjoxLCJyb290Ijp7ImFueV9vZiI6W3siZmlsZW5hbWVfdGVybXMiOlsi7oCAYWEiXX0seyJmaWxlbmFtZV90ZXJtcyI6WyLwn5iAYWEiXX1dfX0';
    expect(decodeRawExpressionJSON(golden)).toBe(wireJSON);
    expect(encodeCatalogExpression(expression)).toBe(golden);
    expect(decodeCatalogExpression(golden)).toEqual({
      version: 1,
      root: { anyOf: [{ filenameTerms: ['\uE000aa'] }, { filenameTerms: ['😀aa'] }] }
    });
  });

  it('matches Go HTML-safe JSON/base64 escaping for special Unicode characters', () => {
    const expression = {
      version: 1 as const,
      root: {
        anyOf: [
          { filenameTerms: ['a<>&'] },
          { filenameTerms: ['other'] }
        ]
      }
    };
    const wireJSON = '{"version":1,"root":{"any_of":[{"filename_terms":["a\\u003c\\u003e\\u0026"]},{"filename_terms":["other"]}]}}';
    const golden = 'eyJ2ZXJzaW9uIjoxLCJyb290Ijp7ImFueV9vZiI6W3siZmlsZW5hbWVfdGVybXMiOlsiYVx1MDAzY1x1MDAzZVx1MDAyNiJdfSx7ImZpbGVuYW1lX3Rlcm1zIjpbIm90aGVyIl19XX19';
    const encodedJSON = atob(golden.replace(/-/gu, '+').replace(/_/gu, '/') + '='.repeat((4 - golden.length % 4) % 4));
    expect(encodedJSON).toBe(wireJSON);
    expect(encodeCatalogExpression(expression)).toBe(golden);
    expect(decodeCatalogExpression(golden)).toEqual(expression);
  });

  it('uses escaped UTF-8 bytes for the just-under/over canonical size boundary', () => {
    const justUnder = encodeCatalogExpression(sizedExpression(170));
    const decoded = atob(justUnder.replace(/-/gu, '+').replace(/_/gu, '/') + '='.repeat((4 - justUnder.length % 4) % 4));
    expect(new TextEncoder().encode(decoded).byteLength).toBe(4095);
    expect(() => encodeCatalogExpression(sizedExpression(172))).toThrow('Boolean catalog expression is too large.');
  });

  it('matches the RFC3339Nano JSON/base64 golden and rejects noncanonical tail bits', () => {
    const expression = {
      version: 1 as const,
      root: {
        anyOf: [
          { captureAfter: '2026-08-23T12:00:05.000Z' },
          { captureBefore: '2026-08-23T12:00:05.120Z' }
        ]
      }
    };
    const wireJSON = '{"version":1,"root":{"any_of":[{"capture_after":"2026-08-23T12:00:05Z"},{"capture_before":"2026-08-23T12:00:05.12Z"}]}}';
    const golden = 'eyJ2ZXJzaW9uIjoxLCJyb290Ijp7ImFueV9vZiI6W3siY2FwdHVyZV9hZnRlciI6IjIwMjYtMDgtMjNUMTI6MDA6MDVaIn0seyJjYXB0dXJlX2JlZm9yZSI6IjIwMjYtMDgtMjNUMTI6MDA6MDUuMTJaIn1dfX0';
    expect(JSON.parse(atob(golden.replace(/-/gu, '+').replace(/_/gu, '/') + '='.repeat((4 - golden.length % 4) % 4)))).toEqual(JSON.parse(wireJSON));
    expect(encodeCatalogExpression(expression)).toBe(golden);
    expect(decodeCatalogExpression(golden)).toEqual({
      version: 1,
      root: { anyOf: [{ captureAfter: '2026-08-23T12:00:05Z' }, { captureBefore: '2026-08-23T12:00:05.12Z' }] }
    });

    const alphabet = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_';
    const tailBits = golden.length % 4 === 2 ? 4 : golden.length % 4 === 3 ? 2 : 0;
    expect(tailBits).toBeGreaterThan(0);
    const lastIndex = alphabet.indexOf(golden.at(-1)!);
    const noncanonical = `${golden.slice(0, -1)}${alphabet[lastIndex | 1]}`;
    expect(decodeCatalogExpression(noncanonical)).toEqual({ error: 'Boolean catalog expression is malformed.' });
  });

  it('preserves RFC3339Nano expression precision and rejects invalid calendars', () => {
    const expression = {
      version: 1 as const,
      root: {
        anyOf: [
          { captureAfter: '2026-08-23T12:00:05.123456789Z' },
          { captureBefore: '2026-08-23T12:00:06.120000000Z' }
        ]
      }
    };
    const normalized = {
      version: 1 as const,
      root: {
        anyOf: [
          { captureAfter: '2026-08-23T12:00:05.123456789Z' },
          { captureBefore: '2026-08-23T12:00:06.12Z' }
        ]
      }
    };
    const golden = 'eyJ2ZXJzaW9uIjoxLCJyb290Ijp7ImFueV9vZiI6W3siY2FwdHVyZV9hZnRlciI6IjIwMjYtMDgtMjNUMTI6MDA6MDUuMTIzNDU2Nzg5WiJ9LHsiY2FwdHVyZV9iZWZvcmUiOiIyMDI2LTA4LTIzVDEyOjAwOjA2LjEyWiJ9XX19';
    expect(normalizeCatalogExpression(expression)).toEqual(normalized);
    expect(encodeCatalogExpression(expression)).toBe(golden);
    expect(decodeCatalogExpression(golden)).toEqual(normalized);
    expect(normalizeCatalogExpression({
      version: 1,
      root: {
        anyOf: [
          { captureAfter: '2026-08-23T12:00:05.123456789Z', captureBefore: '2026-08-23T12:00:05.123456790Z' },
          { filenameTerms: ['forest'] }
        ]
      }
    })).not.toHaveProperty('error');
    expect(normalizeCatalogExpression({
      version: 1,
      root: {
        anyOf: [
          { captureAfter: '2026-02-29T12:00:00.123456789Z' },
          { captureBefore: '2026-03-01T12:00:00Z' }
        ]
      }
    })).toEqual({ error: 'Boolean clause capture dates must be valid UTC instants.' });
  });

  it('rejects duplicate-only, empty, mixed, and over-bounded expressions', () => {
    expect(normalizeCatalogExpression({ version: 1, root: { anyOf: [{ filenameTerms: ['lake'] }, { filenameTerms: ['lake'] }] } })).toEqual({ error: 'OR needs at least two different clauses.' });
    expect(normalizeCatalogExpression({ version: 1, root: { anyOf: [{}, { filenameTerms: ['lake'] }] } })).toEqual({ error: 'OR clauses cannot be empty.' });
    expect(normalizeCatalogFilter({ expression, q: 'mixed' })).toEqual({ error: 'Boolean expressions cannot be combined with scalar filters.' });
    for (const scalar of [
      { captureAfter: '2026-01-01T00:00:00Z' },
      { captureBefore: '2027-01-01T00:00:00Z' },
      { tagIDs: [lake] },
      { tagBranchIDs: [forest] },
      { favorite: true },
      { ratingMin: 1 },
      { libraryFavorite: true },
      { libraryRatingMin: 1 }
    ]) {
      expect(normalizeCatalogFilter({ expression, ...scalar })).toEqual({ error: 'Boolean expressions cannot be combined with scalar filters.' });
    }
    expect(normalizeCatalogFilter({ expression, sort: 'filename_ascending' })).not.toHaveProperty('error');
    expect(normalizeCatalogExpression({ version: 1, root: { anyOf: Array.from({ length: 5 }, (_, index) => ({ filenameTerms: [`term${index}`] })) } })).toEqual({ error: 'Use between two and 4 OR clauses.' });
    expect(normalizeCatalogExpression({ version: 1, root: { anyOf: [{ filenameTerms: ['aaa', 'bbb', 'ccc', 'ddd', 'eee'] }, { filenameTerms: ['forest'] }] } })).toEqual({ error: 'Use no more than four filename terms per OR clause.' });
    expect(normalizeCatalogExpression({ version: 1, root: { anyOf: [{ tagIDs: Array.from({ length: 9 }, (_, index) => `00000000-0000-4000-8000-${String(index + 1).padStart(12, '0')}`) }, { filenameTerms: ['forest'] }] } })).toEqual({ error: 'Choose no more than 8 tag filters.' });
  });

  it('rejects the predecessor flat any_of wire shape at the decode boundary', () => {
    const flat = btoa(JSON.stringify({ version: 1, any_of: [{ filename_terms: ['lake'] }, { filename_terms: ['forest'] }] }))
      .replace(/\+/gu, '-').replace(/\//gu, '_').replace(/=+$/u, '');
    expect(decodeCatalogExpression(flat)).toEqual({ error: 'Boolean catalog expression must use version 1.' });
  });

  it('accepts harmless member order/whitespace but rejects duplicate decoded keys', () => {
    const spaced = encodeRawExpressionJSON(
      ' { "root" : { "any_of" : [ { "filename_terms" : [ "lake" ] }, { "filename_terms" : [ "forest" ] } ] }, "version" : 1 } '
    );
    expect(decodeCatalogExpression(spaced)).toEqual({
      version: 1,
      root: { anyOf: [{ filenameTerms: ['forest'] }, { filenameTerms: ['lake'] }] }
    });
    for (const separator of ['\u2028', '\u2029']) {
      const raw = `{"version":1,"root":{"any_of":[{"filename_terms":["one${separator}"]},{"filename_terms":["two"]}]}}`;
      expect(decodeCatalogExpression(encodeRawExpressionJSON(raw))).toEqual({ error: 'Boolean filename terms must use canonical whitespace.' });
    }

    const clauses = '[{"filename_terms":["lake"]},{"filename_terms":["forest"]}]';
    const duplicates = [
      `{"version":1,"version":1,"root":{"any_of":${clauses}}}`,
      `{"version":1,"vers\\u0069on":1,"root":{"any_of":${clauses}}}`,
      `{"version":1,"root":{"any_of":${clauses}},"root":{"any_of":${clauses}}}`,
      `{"version":1,"root":{"any_of":[{"filename_terms":["lake"],"filename_terms":["lake"]},{"filename_terms":["forest"]}]}}`,
      `{"version":1,"root":{"any_of":[{"filename_terms":["lake"],"filen\\u0061me_terms":["lake"]},{"filename_terms":["forest"]}]}}`
    ];
    for (const json of duplicates) {
      expect(decodeCatalogExpression(encodeRawExpressionJSON(json))).toEqual({ error: 'Boolean catalog expression is malformed.' });
    }
  });

  it('accepts only exact integer JSON number tokens', () => {
    const clauses = '[{"filename_terms":["lake"]},{"filename_terms":["forest"]}]';
    const exact = encodeRawExpressionJSON(`{"version":1,"root":{"any_of":${clauses}}}`);
    expect(decodeCatalogExpression(exact)).toEqual({
      version: 1,
      root: { anyOf: [{ filenameTerms: ['forest'] }, { filenameTerms: ['lake'] }] }
    });
    for (const version of ['1.0', '1e0', '01', `1${'0'.repeat(400)}`]) {
      const encoded = encodeRawExpressionJSON(`{"version":${version},"root":{"any_of":${clauses}}}`);
      expect(decodeCatalogExpression(encoded)).toEqual({ error: 'Boolean catalog expression is malformed.' });
    }
  });

  it('bounds raw base64url input before decoding', () => {
    const atobSpy = vi.spyOn(globalThis, 'atob');
    try {
      expect(decodeCatalogExpression('A'.repeat(MAX_EXPRESSION_ENCODED_BYTES + 1))).toEqual({
        error: 'Boolean catalog expression is malformed.'
      });
      expect(atobSpy).not.toHaveBeenCalled();

      // The Go-side bound is deliberately generous: this exact length can
      // decode to 4098 bytes and is then rejected by the JSON byte limit.
      expect(decodeCatalogExpression('A'.repeat(MAX_EXPRESSION_ENCODED_BYTES))).toEqual({
        error: 'Boolean catalog expression is too large.'
      });
      expect(atobSpy).toHaveBeenCalledTimes(1);
    } finally {
      atobSpy.mockRestore();
    }
  });

  it('rejects unpaired UTF-16 surrogates but retains valid emoji pairs', () => {
    for (const surrogate of ['\\ud800', '\\udc00']) {
      const raw = `{"version":1,"root":{"any_of":[{"filename_terms":["one${surrogate}"]},{"filename_terms":["two"]}]}}`;
      expect(decodeCatalogExpression(encodeRawExpressionJSON(raw))).toEqual({ error: 'Boolean catalog expression is malformed.' });
    }
    const valid = encodeRawExpressionJSON('{"version":1,"root":{"any_of":[{"filename_terms":["😀aa"]},{"filename_terms":["forest"]}]}}');
    expect(decodeCatalogExpression(valid)).toEqual({
      version: 1,
      root: { anyOf: [{ filenameTerms: ['forest'] }, { filenameTerms: ['😀aa'] }] }
    });
  });
});

describe('catalog selector v7 wire boundary', () => {
  it('emits the explicit empty scalar and exact current sort', () => {
    const normalized = normalizeCatalogSelector({});
    expect(normalized).not.toHaveProperty('error');
    if ('error' in normalized) return;
    expect(normalized.selector).toEqual({ version: 7, scalar: {}, sort: 'capture_newest' });
    expect(normalized.canonicalJSON).toBe('{"version":7,"scalar":{},"sort":"capture_newest"}');
    expect(encodeCatalogSelector({})).toEqual(normalized.selector);
  });

  it('matches Go selector field order, scalar normalization, and opaque album binding', () => {
    const normalized = normalizeCatalogSelector({
      q: '  Cafe\u0301   lake  ',
      captureAfter: '2026-08-23T12:00:05.000Z',
      captureBefore: '2026-08-24T12:00:06.120Z',
      favorite: true,
      ratingMin: 4,
      libraryFavorite: true,
      libraryRatingMin: 2,
      tagIDs: ['BBBBBBBB-BBBB-4BBB-8BBB-BBBBBBBBBBBB'],
      tagBranchIDs: ['aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa'],
      sort: 'filename_ascending'
    }, 'CCCCCCCC-CCCC-4CCC-8CCC-CCCCCCCCCCCC');
    expect(normalized).not.toHaveProperty('error');
    if ('error' in normalized) return;
    expect(normalized.selector).toEqual({
      version: 7,
      scalar: {
        filename_terms: ['Café', 'lake'],
        capture_after: '2026-08-23T12:00:05Z',
        capture_before: '2026-08-24T12:00:06.12Z',
        album_id: 'cccccccc-cccc-4ccc-8ccc-cccccccccccc',
        favorite: true,
        rating_min: 4,
        library_favorite: true,
        library_rating_min: 2,
        tag_ids: ['bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb'],
        tag_branch_ids: ['aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa']
      },
      sort: 'filename_ascending'
    });
    expect(normalized.canonicalJSON).toBe(
      '{"version":7,"scalar":{"filename_terms":["Café","lake"],"capture_after":"2026-08-23T12:00:05Z","capture_before":"2026-08-24T12:00:06.12Z","album_id":"cccccccc-cccc-4ccc-8ccc-cccccccccccc","favorite":true,"rating_min":4,"library_favorite":true,"library_rating_min":2,"tag_ids":["bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"],"tag_branch_ids":["aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"]},"sort":"filename_ascending"}'
    );
  });

  it('lowers the existing Boolean expression shape without adding private or unsupported lanes', () => {
    const normalized = normalizeCatalogSelector({
      expression: {
        version: 1,
        root: {
          anyOf: [
            { filenameTerms: ['summer lake'], captureAfter: '2026-02-03T00:00:00Z' },
            { filenameTerms: ['forest'], tagBranchIDs: ['BBBBBBBB-BBBB-4BBB-8BBB-BBBBBBBBBBBB'] }
          ]
        }
      },
      sort: 'capture_oldest'
    });
    expect(normalized).not.toHaveProperty('error');
    if ('error' in normalized) return;
    expect(normalized.selector).toEqual({
      version: 7,
      expression: {
        version: 1,
        root: {
          any_of: [
            { filename_terms: ['forest'], tag_branch_ids: ['bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb'] },
            { filename_terms: ['summer lake'], capture_after: '2026-02-03T00:00:00Z' }
          ]
        }
      },
      sort: 'capture_oldest'
    });
  });

  it('rejects an album plus Boolean expression and malformed selectors before the request boundary', () => {
    const expression = {
      version: 1 as const,
      root: { anyOf: [{ filenameTerms: ['summer'] }, { filenameTerms: ['forest'] }] }
    };
    expect(normalizeCatalogSelector({ expression }, 'not-an-album')).toEqual({ error: 'Album identity must be a valid UUID.' });
    expect(normalizeCatalogSelector({ expression }, '00000000-0000-4000-8000-000000000001')).toEqual({
      error: 'Boolean expression cannot be combined with an album context.'
    });
  });
});

describe('safe catalog URL state', () => {
  it('omits released defaults and never serializes private catalog scope', () => {
    const search = serializeCatalogURLState({
      view: 'folders',
      filter: { q: 'mountain lake', sort: 'filename_ascending' }
    });
    expect(search).toBe('?view=folders&q=mountain+lake&sort=filename_ascending');
    expect(search).not.toMatch(/(?:^|[?&])(library_id|source_id|folder|cursor|auth|path)=/i);
  });

  it('round-trips an opaque expression while keeping sort top-level', () => {
    const search = serializeCatalogURLState({ view: 'timeline', filter: { expression: booleanExpression, sort: 'filename_ascending' } });
    expect(search).toMatch(/^\?expr=[A-Za-z0-9_-]+&sort=filename_ascending$/u);
    expect(search).not.toContain('summer');
    const canonicalExpression = normalizeCatalogExpression(booleanExpression);
    expect(parseCatalogURLState(search).state).toEqual({ view: 'timeline', filter: { expression: canonicalExpression, sort: 'filename_ascending' } });
    expect(parseCatalogURLState(search).canonical).toBe(true);
  });

  it('drops mixed expression/scalar URL state and rejects expression context combinations', () => {
    const encoded = encodeCatalogExpression(booleanExpression);
    const mixed = parseCatalogURLState(`?expr=${encoded}&q=mountain`);
    expect(mixed.state.filter).toEqual({ q: 'mountain' });
    expect(mixed.canonicalSearch).toBe('?q=mountain');
    expect(() => serializeCatalogURLState({ view: 'timeline', albumID: '00000000-0000-4000-8000-000000000003', filter: { expression: booleanExpression } })).toThrow('Boolean expression cannot be combined');
    expect(() => serializeCatalogURLState({ view: 'timeline', searchResultID: '00000000-0000-4000-8000-000000000003', filter: { expression: booleanExpression } })).toThrow('Boolean expression cannot be combined');
    expect(parseCatalogURLState(`?expr=${encoded}&album=00000000-0000-4000-8000-000000000003`).state.filter).toEqual({});
  });

  it('parses, validates, and canonicalizes unknown, repeated, and invalid safe parameters', () => {
    const parsed = parseCatalogURLState(
      '?view=folders&q=mountain%20%20lake&q=private&capture_after=2026-02-31T04%3A05%3A00Z&secret=do-not-keep'
    );
    expect(parsed.state).toEqual({ view: 'folders', filter: {} });
    expect(parsed.canonicalSearch).toBe('?view=folders');
    expect(parsed.canonical).toBe(false);
  });

  it('keeps Trash as a canonical root view without carrying catalog predicates', () => {
    expect(serializeCatalogURLState({ view: 'trash', filter: { q: 'mountain', favorite: true } })).toBe('?view=trash');
    const parsed = parseCatalogURLState('?view=trash&q=mountain&album=00000000-0000-4000-8000-000000000001');
    expect(parsed.state).toEqual({ view: 'trash', filter: {} });
    expect(parsed.canonicalSearch).toBe('?view=trash');
    expect(parsed.canonical).toBe(false);
  });

  it('round-trips effective dates and a non-default sort', () => {
    const state = parseCatalogURLState(
      '?q=mountain&capture_after=2026-02-03T04%3A05%3A00.000Z&capture_before=2026-02-04T04%3A05%3A00.000Z&sort=import_oldest'
    );
    expect(state.state).toEqual({
      view: 'timeline',
      filter: {
        q: 'mountain',
        captureAfter: '2026-02-03T04:05:00.000Z',
        captureBefore: '2026-02-04T04:05:00.000Z',
        sort: 'import_oldest'
      }
    });
    expect(state.canonical).toBe(true);
  });

  it('round-trips canonical quoted filename phrases through the safe URL', () => {
    const search = serializeCatalogURLState({ view: 'timeline', filter: { q: '  family   "lake 2026" ' } });
    expect(search).toBe('?q=family+%22lake+2026%22');
    const parsed = parseCatalogURLState(search);
    expect(parsed.state.filter.q).toBe('family "lake 2026"');
    expect(parsed.canonical).toBe(true);
  });

  it('canonicalizes opaque exact and branch tag predicates with exact dominance', () => {
    const exact = 'AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA';
    const branch = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
    const search = serializeCatalogURLState({
      view: 'timeline',
      filter: { tagIDs: [exact, exact], tagBranchIDs: [branch, exact.toLowerCase()] }
    });
    expect(search).toBe(`?tag=${exact.toLowerCase()}&tag_branch=${branch}`);
    expect(parseCatalogURLState(search).state.filter).toEqual({
      tagIDs: [exact.toLowerCase()],
      tagBranchIDs: [branch]
    });
  });

  it('retains valid stale UUIDs, drops malformed URL values, and caps the combined list', () => {
    const valid = Array.from({ length: 9 }, (_, index) => `00000000-0000-4000-8000-${String(index + 1).padStart(12, '0')}`);
    const parsed = parseCatalogURLState(`?tag=${valid[0]}&tag=${valid[1]}&tag_branch=${valid[2]}&tag_branch=not-a-uuid&tag=${valid.slice(3).join('&tag=')}`);
    expect(parsed.state.filter.tagIDs).toEqual([valid[0], valid[1], valid[3], valid[4], valid[5], valid[6], valid[7], valid[8]]);
    expect(parsed.state.filter.tagBranchIDs).toBeUndefined();
    expect(parsed.canonicalSearch).not.toContain('not-a-uuid');
    expect(parsed.canonicalSearch).not.toContain('library_id');
    expect(parsed.canonicalSearch).not.toContain('source_id');
    expect(parsed.canonicalSearch).not.toContain('folder');
    expect(parsed.canonicalSearch).not.toContain('cursor');
  });

  it('rejects over-cap programmatic predicates before a request is built', () => {
    const ids = Array.from({ length: 9 }, (_, index) => `00000000-0000-4000-8000-${String(index + 1).padStart(12, '0')}`);
    expect(normalizeCatalogFilter({ tagIDs: ids })).toEqual({ error: 'Choose no more than 8 tag filters.' });
  });

  it('round-trips the closed private favorite and rating predicates conjunctively', () => {
    const search = serializeCatalogURLState({ view: 'timeline', filter: { favorite: true, ratingMin: 4 } });
    expect(search).toBe('?favorite=1&rating_min=4');
    expect(parseCatalogURLState(search).state.filter).toEqual({ favorite: true, ratingMin: 4 });
    expect(normalizeCatalogFilter({ favorite: 'yes' })).toHaveProperty('error');
    expect(normalizeCatalogFilter({ ratingMin: '0' })).toHaveProperty('error');
  });

  it('keeps library favorite and rating predicates on distinct conjunctive URL keys', () => {
    const search = serializeCatalogURLState({
      view: 'timeline',
      filter: { favorite: true, ratingMin: 4, libraryFavorite: true, libraryRatingMin: 2 }
    });
    expect(search).toBe('?favorite=1&rating_min=4&library_favorite=1&library_rating_min=2');
    expect(parseCatalogURLState(search).state.filter).toEqual({
      favorite: true,
      ratingMin: 4,
      libraryFavorite: true,
      libraryRatingMin: 2
    });
    expect(normalizeCatalogFilter({ libraryFavorite: 'yes' })).toHaveProperty('error');
    expect(normalizeCatalogFilter({ libraryRatingMin: '0' })).toHaveProperty('error');
  });

  it('drops repeated or malformed private predicate values from the canonical URL', () => {
    const parsed = parseCatalogURLState('?favorite=1&favorite=1&rating_min=6&scope=user&user_id=private');
    expect(parsed.state.filter).toEqual({});
    expect(parsed.canonicalSearch).toBe('');
    expect(parsed.canonical).toBe(false);
    expect(parsed.canonicalSearch).not.toMatch(/scope|user_id/);
  });

  it('drops repeated or malformed library predicate values from the canonical URL', () => {
    const parsed = parseCatalogURLState('?library_favorite=1&library_favorite=1&library_rating_min=6&scope=library');
    expect(parsed.state.filter).toEqual({});
    expect(parsed.canonicalSearch).toBe('');
    expect(parsed.canonicalSearch).not.toMatch(/scope/);
  });

  it('round-trips a valid stale album ID as a lowercase opaque URL predicate', () => {
    const uppercase = 'AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA';
    const state = parseCatalogURLState(`?album=${uppercase}&q=mountain`);
    expect(state.state).toEqual({ view: 'timeline', albumID: uppercase.toLowerCase(), filter: { q: 'mountain' } });
    expect(state.canonicalSearch).toBe(`?album=${uppercase.toLowerCase()}&q=mountain`);
    expect(state.canonical).toBe(false);
    expect(serializeCatalogURLState({ view: 'timeline', albumID: uppercase, filter: {} })).toBe(`?album=${uppercase.toLowerCase()}`);
    expect(normalizeAlbumID('00000000-0000-4000-8000-000000000099')).toBe('00000000-0000-4000-8000-000000000099');
  });

  it('round-trips one opaque Places result without replaying ordinary filters', () => {
    const uppercase = 'AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA';
    const parsed = parseCatalogURLState(`?place=${uppercase}&q=mountain`);
    expect(parsed.state).toEqual({ view: 'timeline', placeResultID: uppercase.toLowerCase(), filter: {} });
    expect(parsed.canonicalSearch).toBe(`?place=${uppercase.toLowerCase()}`);
    expect(parsed.canonical).toBe(false);
    expect(serializeCatalogURLState({ view: 'timeline', placeResultID: uppercase, filter: {} })).toBe(`?place=${uppercase.toLowerCase()}`);
  });

  it('drops invalid, duplicate, and contradictory Places URL state', () => {
    expect(parseCatalogURLState('?place=not-a-uuid').state).toEqual({ view: 'timeline', filter: {} });
    expect(parseCatalogURLState(`?place=${'0'.repeat(8)}-0000-4000-8000-000000000001&place=${'0'.repeat(8)}-0000-4000-8000-000000000002`).state).toEqual({ view: 'timeline', filter: {} });
    expect(parseCatalogURLState(`?album=${'0'.repeat(8)}-0000-4000-8000-000000000001&place=${'0'.repeat(8)}-0000-4000-8000-000000000002`).state).toEqual({
      view: 'timeline',
      albumID: '00000000-0000-4000-8000-000000000001',
      filter: {}
    });
    expect(parseCatalogURLState(`?view=folders&place=${'0'.repeat(8)}-0000-4000-8000-000000000002`).state).toEqual({ view: 'folders', filter: {} });
    expect(() => serializeCatalogURLState({ view: 'timeline', albumID: '00000000-0000-4000-8000-000000000001', placeResultID: '00000000-0000-4000-8000-000000000002', filter: {} })).toThrow('Place result cannot be combined');
  });

  it('round-trips Search results with only an opaque URL identity', () => {
    const uppercase = 'AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA';
    const parsed = parseCatalogURLState(`?search=${uppercase}&q=private&sort=filename_ascending`);
    expect(parsed.state).toEqual({ view: 'timeline', searchResultID: uppercase.toLowerCase(), filter: {} });
    expect(parsed.canonicalSearch).toBe(`?search=${uppercase.toLowerCase()}`);
    expect(parsed.canonical).toBe(false);
    expect(serializeCatalogURLState({ view: 'timeline', searchResultID: uppercase, filter: { q: 'private' } })).toBe(`?search=${uppercase.toLowerCase()}`);
  });

  it('keeps album/place precedence and rejects Search combinations programmatically', () => {
    const album = '00000000-0000-4000-8000-000000000001';
    const place = '00000000-0000-4000-8000-000000000002';
    expect(parseCatalogURLState(`?search=${album}&album=${place}`).state).toEqual({ view: 'timeline', albumID: place, filter: {} });
    expect(parseCatalogURLState(`?search=${album}&place=${place}`).state).toEqual({ view: 'timeline', placeResultID: place, filter: {} });
    expect(parseCatalogURLState(`?view=folders&search=${album}`).state).toEqual({ view: 'folders', filter: {} });
    expect(parseCatalogURLState('?search=not-a-uuid&q=mountain').state).toEqual({ view: 'timeline', filter: { q: 'mountain' } });
    expect(() => serializeCatalogURLState({ view: 'timeline', searchResultID: album, albumID: place, filter: {} })).toThrow('Search result cannot be combined');
    expect(() => serializeCatalogURLState({ view: 'folders', searchResultID: album, filter: {} })).toThrow('Search result cannot be combined');
  });

  it('silently drops malformed and repeated album URL values', () => {
    expect(parseCatalogURLState('?album=not-a-uuid').state).toEqual({ view: 'timeline', filter: {} });
    expect(parseCatalogURLState('?album=%2000000000-0000-4000-8000-000000000001').state).toEqual({ view: 'timeline', filter: {} });
    expect(parseCatalogURLState('?album=00000000-0000-4000-8000-000000000001&album=00000000-0000-4000-8000-000000000002').state).toEqual({ view: 'timeline', filter: {} });
    expect(parseCatalogURLState('?album=not-a-uuid').canonicalSearch).toBe('');
    expect(parseCatalogURLState('?album=not-a-uuid&album=also-bad').canonicalSearch).toBe('');
  });

  it('rejects malformed album IDs when constructing a URL programmatically', () => {
    expect(() => serializeCatalogURLState({ view: 'timeline', albumID: 'private/path', filter: {} })).toThrow('Album identity must be a valid UUID.');
  });
});
