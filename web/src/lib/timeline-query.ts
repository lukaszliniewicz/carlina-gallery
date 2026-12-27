import {
  DEFAULT_CATALOG_SORT,
  catalogFilterFromInput,
  catalogFilterInputFromFilter,
  datetimeLocalToRFC3339,
  normalizeAlbumID,
  normalizeCatalogFilter,
  rfc3339ToDatetimeLocal,
  type CatalogFilter,
  type CatalogFilterInput,
  type CatalogSort
} from './catalog-query';
import type { TimelineQuery } from './gallery';

export { datetimeLocalToRFC3339, rfc3339ToDatetimeLocal } from './catalog-query';

export type TimelineDateBasis = NonNullable<TimelineQuery['dateBasis']>;
export type TimelineDirection = NonNullable<TimelineQuery['direction']>;
export type TimelineSourceKind = NonNullable<TimelineQuery['sourceKind']>;
export type TimelineLocation = NonNullable<TimelineQuery['location']>;

/** The legacy basis fields remain for clients restoring the v1 shape. */
export type TimelineFilterValues = {
  text?: CatalogFilterInput['text'];
  q?: CatalogFilterInput['q'];
  captureAfter?: CatalogFilterInput['captureAfter'];
  captureBefore?: CatalogFilterInput['captureBefore'];
  sort?: CatalogFilterInput['sort'];
  tagIDs?: CatalogFilterInput['tagIDs'];
  tagBranchIDs?: CatalogFilterInput['tagBranchIDs'];
  analysisTagIDs?: string[];
  analysisTagBranchIDs?: string[];
  favorite?: boolean;
  ratingMin?: string;
  libraryFavorite?: boolean;
  libraryRatingMin?: string;
  dateBasis: TimelineDateBasis;
  direction: TimelineDirection;
  from: string;
  before: string;
  sourceKind: TimelineSourceKind | '';
  location: TimelineLocation | '';
};

export type TimelineFolderContext = {
  sourceID: string;
  sourceKind: 'nextcloud_dav' | 'local_readonly';
  folder: string;
  label: string;
};

export type PreparedTimelineQuery = {
  query: TimelineQuery;
  values: TimelineFilterValues;
};

const defaultValues: TimelineFilterValues = {
  q: '',
  captureAfter: '',
  captureBefore: '',
  sort: DEFAULT_CATALOG_SORT,
  dateBasis: 'capture',
  direction: 'newest',
  from: '',
  before: '',
  sourceKind: '',
  location: '',
  tagIDs: [],
  tagBranchIDs: [],
  favorite: false,
  ratingMin: '',
  libraryFavorite: false,
  libraryRatingMin: ''
};

export function defaultTimelineFilterValues(): TimelineFilterValues {
  return { ...defaultValues };
}

export function timelineFilterValuesFromQuery(query: TimelineQuery): TimelineFilterValues {
  const sort = query.sort ?? legacySort(query.dateBasis, query.direction);
  const filterValues = catalogFilterInputFromFilter({
    text: query.text,
    q: query.q,
    captureAfter: query.captureAfter,
    captureBefore: query.captureBefore,
    sort,
    tagIDs: query.tagIDs,
    tagBranchIDs: query.tagBranchIDs,
    analysisTagIDs: query.analysisTagIDs,
    analysisTagBranchIDs: query.analysisTagBranchIDs,
    expression: query.expression
  });
  return {
    ...defaultValues,
    ...filterValues,
    // Keep the legacy basis-dependent range separate from the successor's
    // effective-capture range.  Treating these as aliases would silently
    // change an import-basis query when an older client state is restored.
    from: query.after ? rfc3339ToDatetimeLocal(query.after) : '',
    before: query.before ? rfc3339ToDatetimeLocal(query.before) : '',
    dateBasis: query.dateBasis ?? legacyDateBasis(sort),
    direction: query.direction ?? legacyDirection(sort),
    sourceKind: query.sourceKind ?? '',
    location: query.location ?? ''
    ,favorite: query.favorite === true
    ,ratingMin: query.ratingMin === undefined ? '' : String(query.ratingMin)
    ,libraryFavorite: query.libraryFavorite === true
    ,libraryRatingMin: query.libraryRatingMin === undefined ? '' : String(query.libraryRatingMin)
  };
}

export function prepareTimelineQuery(
  values: TimelineFilterValues,
  libraryIDs: string[],
  context?: TimelineFolderContext | null,
  albumID?: string
): PreparedTimelineQuery | { error: string } {
  const normalizedAlbumID = albumID === undefined ? undefined : normalizeAlbumID(albumID);
  if (albumID !== undefined && !normalizedAlbumID) return { error: 'Album identity must be a valid UUID.' };
  if (values.dateBasis !== 'capture' && values.dateBasis !== 'import') {
    return { error: 'Choose a valid date basis.' };
  }
  if (values.direction !== 'newest' && values.direction !== 'oldest') {
    return { error: 'Choose a valid order.' };
  }
  if (values.sourceKind && !['managed', 'nextcloud_dav', 'local_readonly'].includes(values.sourceKind)) {
    return { error: 'Choose a valid source.' };
  }
  if (values.location && values.location !== 'present' && values.location !== 'absent') {
    return { error: 'Choose a valid location filter.' };
  }

  const effective = catalogFilterFromInput({
    text: values.text,
    q: values.q,
    captureAfter: values.captureAfter,
    captureBefore: values.captureBefore,
    sort: values.sort,
    tagIDs: values.tagIDs,
    tagBranchIDs: values.tagBranchIDs,
    analysisTagIDs: values.analysisTagIDs,
    analysisTagBranchIDs: values.analysisTagBranchIDs,
    favorite: values.favorite,
    ratingMin: values.ratingMin,
    libraryFavorite: values.libraryFavorite,
    libraryRatingMin: values.libraryRatingMin
  });
  if ('error' in effective) return { error: effective.error };
  const filter = effective.filter;
  const legacyAfter = values.from ? datetimeLocalToRFC3339(values.from) : '';
  if (values.from && !legacyAfter) return { error: 'Enter a valid Captured From date and time.' };
  const legacyBefore = values.before ? datetimeLocalToRFC3339(values.before) : '';
  if (values.before && !legacyBefore) return { error: 'Enter a valid Captured Before date and time.' };
  if (legacyAfter && legacyBefore && Date.parse(legacyAfter) >= Date.parse(legacyBefore)) {
    return { error: 'Captured Before must be later than Captured From.' };
  }
  // Once a closed successor sort is present, do not send the legacy ordering
  // pair alongside it: the server rejects ambiguous mixed contracts. A
  // caller that supplies only the old fields still gets the old wire shape.
  const successorSort = values.sort !== undefined &&
    (values.sort !== DEFAULT_CATALOG_SORT || (values.dateBasis === 'capture' && values.direction === 'newest'));
  const query: TimelineQuery = {
    libraryIDs: uniqueLibraryIDs(libraryIDs),
    ...(normalizedAlbumID ? { albumID: normalizedAlbumID } : {}),
    ...(successorSort ? {} : { dateBasis: values.dateBasis, direction: values.direction }),
    ...(filter.text ? { text: filter.text } : {}),
    ...(filter.q ? { q: filter.q } : {}),
    ...(filter.captureAfter ? { captureAfter: filter.captureAfter } : {}),
    ...(filter.captureBefore ? { captureBefore: filter.captureBefore } : {}),
    ...(legacyAfter ? { after: legacyAfter } : {}),
    ...(legacyBefore ? { before: legacyBefore } : {}),
    ...(successorSort && filter.sort && filter.sort !== DEFAULT_CATALOG_SORT ? { sort: filter.sort } : {}),
    ...(filter.tagIDs?.length ? { tagIDs: filter.tagIDs } : {}),
    ...(filter.tagBranchIDs?.length ? { tagBranchIDs: filter.tagBranchIDs } : {}),
    ...(filter.analysisTagIDs?.length ? { analysisTagIDs: filter.analysisTagIDs } : {}),
    ...(filter.analysisTagBranchIDs?.length ? { analysisTagBranchIDs: filter.analysisTagBranchIDs } : {}),
    ...(filter.favorite ? { favorite: true as const } : {}),
    ...(filter.ratingMin === undefined ? {} : { ratingMin: filter.ratingMin }),
    ...(filter.libraryFavorite ? { libraryFavorite: true as const } : {}),
    ...(filter.libraryRatingMin === undefined ? {} : { libraryRatingMin: filter.libraryRatingMin }),
    ...(context ? { sourceKind: context.sourceKind } : values.sourceKind ? { sourceKind: values.sourceKind } : {}),
    ...(values.location ? { location: values.location } : {})
  };
  if (context && isTimelineFolderContext(context)) {
    query.sourceKind = context.sourceKind;
    query.sourceID = context.sourceID;
    query.folder = context.folder;
  }
  const canonicalValues = catalogFilterInputFromFilter(filter);
  return {
    query,
    values: {
      ...values,
      ...canonicalValues,
      from: legacyAfter ? rfc3339ToDatetimeLocal(legacyAfter) : '',
      before: legacyBefore ? rfc3339ToDatetimeLocal(legacyBefore) : ''
    }
  };
}

export function defaultTimelineQuery(
  libraryIDs: string[],
  context?: TimelineFolderContext | null,
  filter?: CatalogFilter | null,
  albumID?: string
): TimelineQuery {
  const successorSort = filter?.sort && filter.sort !== DEFAULT_CATALOG_SORT ? filter.sort : undefined;
  const successorExpression = Boolean(filter?.expression);
  const query: TimelineQuery = {
    libraryIDs: uniqueLibraryIDs(libraryIDs),
    ...(successorSort ? { sort: successorSort } : successorExpression ? {} : { dateBasis: 'capture' as const, direction: 'newest' as const }),
    ...(albumID ? { albumID } : {}),
    ...(filter?.text ? { text: filter.text } : {}),
    ...(filter?.q ? { q: filter.q } : {}),
    ...(filter?.captureAfter ? { captureAfter: filter.captureAfter } : {}),
    ...(filter?.captureBefore ? { captureBefore: filter.captureBefore } : {}),
    ...(filter?.expression ? { expression: filter.expression } : {}),
    ...(filter?.tagIDs?.length ? { tagIDs: [...filter.tagIDs] } : {}),
    ...(filter?.tagBranchIDs?.length ? { tagBranchIDs: [...filter.tagBranchIDs] } : {}),
    ...(filter?.analysisTagIDs?.length ? { analysisTagIDs: [...filter.analysisTagIDs] } : {}),
    ...(filter?.analysisTagBranchIDs?.length ? { analysisTagBranchIDs: [...filter.analysisTagBranchIDs] } : {}),
    ...(filter?.favorite ? { favorite: true as const } : {}),
    ...(filter?.ratingMin === undefined ? {} : { ratingMin: filter.ratingMin }),
    ...(filter?.libraryFavorite ? { libraryFavorite: true as const } : {}),
    ...(filter?.libraryRatingMin === undefined ? {} : { libraryRatingMin: filter.libraryRatingMin })
  };
  if (context && isTimelineFolderContext(context)) {
    query.sourceKind = context.sourceKind;
    query.sourceID = context.sourceID;
    query.folder = context.folder;
  }
  return query;
}

export function catalogFilterFromTimelineQuery(query: TimelineQuery): CatalogFilter {
  const normalized = normalizeCatalogFilter({
    text: query.text,
    q: query.q,
    captureAfter: query.captureAfter,
    captureBefore: query.captureBefore,
    sort: query.sort ?? legacySort(query.dateBasis, query.direction),
    tagIDs: query.tagIDs,
    tagBranchIDs: query.tagBranchIDs,
    analysisTagIDs: query.analysisTagIDs,
    analysisTagBranchIDs: query.analysisTagBranchIDs,
    expression: query.expression,
    favorite: query.favorite,
    ratingMin: query.ratingMin,
    libraryFavorite: query.libraryFavorite,
    libraryRatingMin: query.libraryRatingMin
  });
  return 'filter' in normalized ? normalized.filter : {};
}

export function applyCatalogFilterToTimelineValues(values: TimelineFilterValues, filter: CatalogFilter): TimelineFilterValues {
  // Optional fields omitted from an empty filter must clear prior values,
  // while source/location context remains owned by the Timeline controls.
  return { ...values, text: undefined, analysisTagIDs: undefined, analysisTagBranchIDs: undefined,
    ...catalogFilterInputFromFilter(filter), from: '', before: '' };
}

function legacySort(dateBasis: TimelineDateBasis | undefined, direction: TimelineDirection | undefined): CatalogSort {
  if (dateBasis === 'import') return direction === 'oldest' ? 'import_oldest' : 'import_newest';
  return direction === 'oldest' ? 'capture_oldest' : DEFAULT_CATALOG_SORT;
}

function legacyDateBasis(sort: CatalogSort): TimelineDateBasis {
  return sort.startsWith('import_') ? 'import' : 'capture';
}

function legacyDirection(sort: CatalogSort): TimelineDirection {
  return sort.endsWith('oldest') ? 'oldest' : 'newest';
}

export function isTimelineFolderContext(value: unknown): value is TimelineFolderContext {
  if (!isRecord(value)) return false;
  return (
    isUUID(value.sourceID) &&
    (value.sourceKind === 'nextcloud_dav' || value.sourceKind === 'local_readonly') &&
    isCanonicalFolder(value.folder) &&
    isGenericSourceLabel(value.label)
  );
}

function uniqueLibraryIDs(values: string[]): string[] {
  return [...new Set(values.filter((value) => isUUID(value)))];
}

function isCanonicalFolder(value: unknown): value is string {
  if (typeof value !== 'string' || value.length === 0 || value.length > 4096 || !value.startsWith('/')) return false;
  if (value === '/') return true;
  return (
    value.normalize('NFC') === value &&
    !value.endsWith('/') &&
    !value.includes('\\') &&
    !/[\u0000-\u001f\u007f]/.test(value) &&
    value.slice(1).split('/').every((segment) => segment.length > 0 && segment !== '.' && segment !== '..')
  );
}

function isGenericSourceLabel(value: unknown): value is string {
  return typeof value === 'string' && /^(?:Nextcloud|Local) source [1-9][0-9]*$/.test(value);
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value);
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}
