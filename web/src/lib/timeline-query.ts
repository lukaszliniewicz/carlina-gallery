import {
  DEFAULT_CATALOG_SORT,
  catalogFilterFromInput,
  catalogFilterInputFromFilter,
  normalizeAlbumID,
  normalizeCatalogFilter,
  type CatalogFilter,
  type CatalogFilterInput
} from './catalog-query';
import type { TimelineQuery } from './gallery';

export { datetimeLocalToRFC3339, rfc3339ToDatetimeLocal } from './catalog-query';

export type TimelineSourceKind = NonNullable<TimelineQuery['sourceKind']>;
export type TimelineLocation = NonNullable<TimelineQuery['location']>;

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
  sourceKind: TimelineSourceKind | '';
  location: TimelineLocation | '';
};

export type TimelineFolderContext = {
  folderID: string;
  sourceKind: 'nextcloud_dav' | 'local_readonly';
  path: string;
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
  const filterValues = catalogFilterInputFromFilter({
    text: query.text,
    q: query.q,
    captureAfter: query.captureAfter,
    captureBefore: query.captureBefore,
    sort: query.sort,
    tagIDs: query.tagIDs,
    tagBranchIDs: query.tagBranchIDs,
    analysisTagIDs: query.analysisTagIDs,
    analysisTagBranchIDs: query.analysisTagBranchIDs,
    expression: query.expression
  });
  return {
    ...defaultValues,
    ...filterValues,
    sourceKind: query.sourceKind ?? '',
    location: query.location ?? '',
    favorite: query.favorite === true,
    ratingMin: query.ratingMin === undefined ? '' : String(query.ratingMin),
    libraryFavorite: query.libraryFavorite === true,
    libraryRatingMin: query.libraryRatingMin === undefined ? '' : String(query.libraryRatingMin)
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
  const query: TimelineQuery = {
    libraryIDs: uniqueLibraryIDs(libraryIDs),
    ...(normalizedAlbumID ? { albumID: normalizedAlbumID } : {}),
    ...(filter.text ? { text: filter.text } : {}),
    ...(filter.q ? { q: filter.q } : {}),
    ...(filter.captureAfter ? { captureAfter: filter.captureAfter } : {}),
    ...(filter.captureBefore ? { captureBefore: filter.captureBefore } : {}),
    ...(filter.sort && filter.sort !== DEFAULT_CATALOG_SORT ? { sort: filter.sort } : {}),
    ...(filter.tagIDs?.length ? { tagIDs: filter.tagIDs } : {}),
    ...(filter.tagBranchIDs?.length ? { tagBranchIDs: filter.tagBranchIDs } : {}),
    ...(filter.analysisTagIDs?.length ? { analysisTagIDs: filter.analysisTagIDs } : {}),
    ...(filter.analysisTagBranchIDs?.length ? { analysisTagBranchIDs: filter.analysisTagBranchIDs } : {}),
    ...(filter.favorite ? { favorite: true as const } : {}),
    ...(filter.ratingMin === undefined ? {} : { ratingMin: filter.ratingMin }),
    ...(filter.libraryFavorite ? { libraryFavorite: true as const } : {}),
    ...(filter.libraryRatingMin === undefined ? {} : { libraryRatingMin: filter.libraryRatingMin }),
    ...(values.sourceKind ? { sourceKind: values.sourceKind } : {}),
    ...(values.location ? { location: values.location } : {}),
    ...folderConditions(context)
  };
  return { query, values: { ...values, ...catalogFilterInputFromFilter(filter) } };
}

export function defaultTimelineQuery(
  libraryIDs: string[],
  context?: TimelineFolderContext | null,
  filter?: CatalogFilter | null,
  albumID?: string
): TimelineQuery {
  return {
    libraryIDs: uniqueLibraryIDs(libraryIDs),
    ...(filter?.sort && filter.sort !== DEFAULT_CATALOG_SORT ? { sort: filter.sort } : {}),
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
    ...(filter?.libraryRatingMin === undefined ? {} : { libraryRatingMin: filter.libraryRatingMin }),
    ...folderConditions(context)
  };
}

function folderConditions(context: TimelineFolderContext | null | undefined): Pick<TimelineQuery, 'sourceKind' | 'folder'> {
  return context ? { sourceKind: context.sourceKind, folder: { id: context.folderID, subfolders: true } } : {};
}

export function catalogFilterFromTimelineQuery(query: TimelineQuery): CatalogFilter {
  const normalized = normalizeCatalogFilter({
    text: query.text,
    q: query.q,
    captureAfter: query.captureAfter,
    captureBefore: query.captureBefore,
    sort: query.sort ?? DEFAULT_CATALOG_SORT,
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
    ...catalogFilterInputFromFilter(filter) };
}

function uniqueLibraryIDs(values: string[]): string[] {
  return [...new Set(values.filter((value) => isUUID(value)))];
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value);
}
