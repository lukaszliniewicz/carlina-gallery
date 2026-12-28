import { describe, expect, it } from 'vitest';

import {
  datetimeLocalToRFC3339,
  catalogFilterFromTimelineQuery,
  applyCatalogFilterToTimelineValues,
  defaultTimelineQuery,
  defaultTimelineFilterValues,
  isTimelineFolderContext,
  prepareTimelineQuery,
  rfc3339ToDatetimeLocal,
  timelineFilterValuesFromQuery
} from './timeline-query';

const libraryID = '00000000-0000-4000-8000-000000000001';
const sourceID = '00000000-0000-4000-8000-000000000002';

describe('Timeline query normalization', () => {
  it('clears removed text and AI predicates without losing source/location context', () => {
    const query = { text: 'garden', analysisTagIDs: ['00000000-0000-4000-8000-000000000101'], sourceKind: 'managed' as const, location: 'absent' as const };
    const values = timelineFilterValuesFromQuery(query);
    const prepared = prepareTimelineQuery(applyCatalogFilterToTimelineValues(values, {}), [libraryID]);
    expect(prepared).toMatchObject({ query: { sourceKind: 'managed', location: 'absent' } });
    if ('error' in prepared) throw new Error(prepared.error);
    expect(prepared.query).not.toHaveProperty('text');
    expect(prepared.query).not.toHaveProperty('analysisTagIDs');
  });
  it('keeps generated-tag filters while preparing and restoring Timeline controls', () => {
    const filter = { analysisTagIDs: ['00000000-0000-4000-8000-000000000101'], analysisTagBranchIDs: ['00000000-0000-4000-8000-000000000102'] };
    const query = defaultTimelineQuery([libraryID], null, filter);
    expect(catalogFilterFromTimelineQuery(query)).toEqual(filter);
    expect(prepareTimelineQuery(timelineFilterValuesFromQuery(query), [libraryID])).toMatchObject({ query: filter });
  });
  it('retains published text through initial queries, editor restore and submit', () => {
    const filter = { text: 'garden', q: 'photo' };
    const query = defaultTimelineQuery([libraryID], null, filter);
    expect(query).toMatchObject(filter);
    expect(catalogFilterFromTimelineQuery(query)).toEqual(filter);
    const values = timelineFilterValuesFromQuery(query);
    expect(values).toMatchObject(filter);
    expect(prepareTimelineQuery(values, [libraryID])).toMatchObject({ query: filter });
  });
  it('builds a root query with only canonical library scope and released defaults', () => {
    expect(defaultTimelineQuery([libraryID, libraryID])).toEqual({
      libraryIDs: [libraryID],
      dateBasis: 'capture',
      direction: 'newest'
    });
  });

  it('does not mix a URL or command successor sort with legacy ordering', () => {
    const query = defaultTimelineQuery([libraryID], null, { q: 'sample-02', sort: 'filename_ascending' });
    expect(query).toEqual({
      libraryIDs: [libraryID],
      q: 'sample-02',
      sort: 'filename_ascending'
    });
    expect(query).not.toHaveProperty('dateBasis');
    expect(query).not.toHaveProperty('direction');
  });

  it('does not add legacy ordering fields to a typed Boolean expression', () => {
    const query = defaultTimelineQuery([libraryID], null, {
      expression: { version: 1, root: { anyOf: [{ filenameTerms: ['lake'] }, { filenameTerms: ['forest'] }] } }
    });
    expect(query).toEqual({
      libraryIDs: [libraryID],
      expression: { version: 1, root: { anyOf: [{ filenameTerms: ['lake'] }, { filenameTerms: ['forest'] }] } }
    });
    expect(query).not.toHaveProperty('dateBasis');
    expect(query).not.toHaveProperty('direction');
  });

  // In much of Europe, no clock showed the second time. A camera may have.
  it.each(['2026-02-03T04:05', '2026-03-29T02:30'])('sends the clock as it was typed: %s', (typed) => {
    const sent = datetimeLocalToRFC3339(typed);
    expect(sent).toBe(`${typed}:00.000Z`);
    expect(rfc3339ToDatetimeLocal(sent!)).toBe(typed);
  });

  it('rejects impossible local dates and equal or reversed ranges before a request is made', () => {
    expect(datetimeLocalToRFC3339('2026-02-31T04:05')).toBeNull();
    expect(
      prepareTimelineQuery(
        { ...defaultTimelineFilterValues(), from: '2026-02-03T04:05', before: '2026-02-03T04:05' },
        [libraryID]
      )
    ).toEqual({ error: 'Captured Before must be later than Captured From.' });
    expect(
      prepareTimelineQuery(
        { ...defaultTimelineFilterValues(), from: 'not-a-date' },
        [libraryID]
      )
    ).toEqual({ error: 'Enter a valid Captured From date and time.' });
    expect(
      prepareTimelineQuery({ ...defaultTimelineFilterValues(), sourceKind: 'connector' as never }, [libraryID])
    ).toEqual({ error: 'Choose a valid source.' });
  });

  it('preserves the explicit filters and attaches only validated Folders context', () => {
    const context = { sourceID, sourceKind: 'nextcloud_dav' as const, folder: '/Photographs/2026', label: 'Nextcloud source 1' };
    const prepared = prepareTimelineQuery(
      {
        dateBasis: 'import',
        direction: 'oldest',
        from: '2026-02-03T04:05',
        before: '2026-02-04T04:05',
        sourceKind: 'local_readonly',
        location: 'present'
      },
      [libraryID, libraryID],
      context
    );
    expect(prepared).toMatchObject({
      query: {
        libraryIDs: [libraryID],
        dateBasis: 'import',
        direction: 'oldest',
        sourceKind: 'nextcloud_dav',
        location: 'present',
        sourceID,
        folder: '/Photographs/2026'
      }
    });
    expect(isTimelineFolderContext(context)).toBe(true);
    expect(isTimelineFolderContext({ ...context, sourceKind: 'managed' })).toBe(false);
    expect(isTimelineFolderContext({ ...context, label: 'DAV https://private.example' })).toBe(false);
    expect(isTimelineFolderContext({ ...context, folder: '/Photographs/../private' })).toBe(false);
  });

  it('maps persisted API values back to compact filter input values without storage', () => {
    const restored = timelineFilterValuesFromQuery({
      dateBasis: 'import',
      direction: 'oldest',
      after: '2026-02-03T04:05:00Z',
      before: '2026-02-04T04:05:00Z',
      sourceKind: 'local_readonly',
      location: 'absent'
    });
    expect(restored).toMatchObject({
      captureAfter: '',
      captureBefore: '',
      from: rfc3339ToDatetimeLocal('2026-02-03T04:05:00Z'),
      before: rfc3339ToDatetimeLocal('2026-02-04T04:05:00Z'),
      dateBasis: 'import',
      direction: 'oldest',
      sourceKind: 'local_readonly',
      location: 'absent'
    });
    expect(prepareTimelineQuery(restored, [libraryID])).toMatchObject({
      query: {
        sort: 'import_oldest',
        after: '2026-02-03T04:05:00.000Z',
        before: '2026-02-04T04:05:00.000Z'
      }
    });
  });

  it('does not reinterpret a legacy import range as an effective capture range', () => {
    const restored = timelineFilterValuesFromQuery({
      dateBasis: 'import',
      direction: 'newest',
      after: '2026-02-03T04:05:00Z'
    });
    const prepared = prepareTimelineQuery(restored, [libraryID]);
    expect(prepared).toMatchObject({ query: { sort: 'import_newest', after: '2026-02-03T04:05:00.000Z' } });
    expect(prepared).not.toMatchObject({ query: { captureAfter: expect.any(String) } });
  });

  it('uses the closed successor sort without mixing it with legacy ordering on ordinary UI apply', () => {
    const restored = timelineFilterValuesFromQuery({ dateBasis: 'import', direction: 'oldest' });
    const prepared = prepareTimelineQuery(restored, [libraryID]);
    expect(prepared).toMatchObject({ query: { sort: 'import_oldest' } });
    expect(prepared).not.toMatchObject({ query: { dateBasis: 'import', direction: 'oldest' } });
  });
});
