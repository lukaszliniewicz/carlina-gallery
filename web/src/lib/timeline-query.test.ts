import { describe, expect, it } from 'vitest';

import {
  datetimeLocalToRFC3339,
  catalogFilterFromTimelineQuery,
  applyCatalogFilterToTimelineValues,
  defaultTimelineQuery,
  defaultTimelineFilterValues,
  prepareTimelineQuery,
  rfc3339ToDatetimeLocal,
  timelineFilterValuesFromQuery
} from './timeline-query';

const libraryID = '00000000-0000-4000-8000-000000000001';
const folderID = '00000000-0000-4000-8000-000000000002';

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
  it('asks only for what differs from the usual timeline', () => {
    expect(defaultTimelineQuery([libraryID, libraryID])).toEqual({ libraryIDs: [libraryID] });
    expect(defaultTimelineQuery([libraryID], null, { q: 'sample-02', sort: 'filename_ascending' })).toEqual({
      libraryIDs: [libraryID],
      q: 'sample-02',
      sort: 'filename_ascending'
    });
  });

  // In much of Europe, no clock showed the second time. A camera may have.
  it.each(['2026-02-03T04:05', '2026-03-29T02:30'])('sends the clock as it was typed: %s', (typed) => {
    const sent = datetimeLocalToRFC3339(typed);
    expect(sent).toBe(`${typed}:00.000Z`);
    expect(rfc3339ToDatetimeLocal(sent!)).toBe(typed);
  });

  it('rejects impossible dates, reversed ranges and unknown sources before a request is made', () => {
    expect(datetimeLocalToRFC3339('2026-02-31T04:05')).toBeNull();
    for (const [values, error] of [
      [{ captureAfter: '2026-02-03T04:05', captureBefore: '2026-02-03T04:05' }, 'Captured Before must be later than Captured From.'],
      [{ captureAfter: 'not-a-date' }, 'Enter a valid Captured From date and time.'],
      [{ sourceKind: 'connector' as never }, 'Choose a valid source.']
    ] as const) {
      expect(prepareTimelineQuery({ ...defaultTimelineFilterValues(), ...values }, [libraryID])).toEqual({ error });
    }
  });

  it('keeps the folder and its kind of source while other filters change', () => {
    const context = { folderID, sourceKind: 'nextcloud_dav' as const, path: 'Photographs/2026' };
    const folder = { sourceKind: 'nextcloud_dav', folder: { id: folderID, subfolders: true } };
    expect(defaultTimelineQuery([libraryID], context)).toEqual({ libraryIDs: [libraryID], ...folder });
    const values = { ...defaultTimelineFilterValues(), sourceKind: 'local_readonly' as const, location: 'present' as const };
    expect(prepareTimelineQuery(values, [libraryID, libraryID], context)).toMatchObject({
      query: { libraryIDs: [libraryID], ...folder, location: 'present' }
    });
  });

  it('fills the controls from a query and gives the same query back', () => {
    const query = { libraryIDs: [libraryID], captureAfter: '2026-02-03T04:05:00.000Z', sort: 'import_oldest' as const, sourceKind: 'local_readonly' as const, location: 'absent' as const };
    const values = timelineFilterValuesFromQuery(query);
    expect(values).toMatchObject({ captureAfter: '2026-02-03T04:05', captureBefore: '', sort: 'import_oldest', sourceKind: 'local_readonly', location: 'absent' });
    expect(prepareTimelineQuery(values, [libraryID])).toMatchObject({ query });
  });
});
