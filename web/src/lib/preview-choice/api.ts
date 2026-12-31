import { fileSize } from '../photos/facts';
import { settingsRequest } from '../settings-api';

export const qualities = ['compact', 'balanced', 'fine'] as const;
/** One with a name, or a number of its own for the program that writes the large previews. */
export type Quality = (typeof qualities)[number] | `q${number}`;
export const lowest = 50;
export const highest = 95;
export const ownNumber = (quality?: Quality) => (quality?.startsWith('q') ? Number(quality.slice(1)) : undefined);
export const formats = ['jpeg', 'jxl'] as const;
export type Format = (typeof formats)[number];

export type Choice = { format: Format; quality: Quality; large_in_advance: boolean };

/**
 * What a choice means for this gallery on this computer. `more_bytes` is what it takes in addition to the previews that are
 * there, and `again_bytes` what it takes to make them all again. The first opening is the one for which the preview has to
 * be made. `score` and `encoder_quality` are the numbers behind the name of a quality. The score is 0 if nobody has measured it.
 */
export type Meaning = Choice & { score: number; encoder_quality: number; bytes: number; more_bytes: number; again_bytes: number; seconds: number; opens_ms: number; first_opens_ms: number };

/** `photos` counts those on their way as well, `ready` those that have their previews. */
export type Meanings = { photos: number; ready: number; measured: boolean; free_bytes: number; choices: Meaning[] };

export type Samples = {
  asset_id: string;
  /** Another one when the file of the photo has changed */
  version: string;
  width: number;
  height: number;
  original: { address: string; bytes: number };
  samples: { quality: Quality; address: string; bytes: number }[];
};

export const same = (one: Choice, other: Choice) =>
  one.format === other.format && one.quality === other.quality && one.large_in_advance === other.large_in_advance;

/** Two digits are enough for an estimate. */
export const roughSize = (bytes: number) => fileSize(Number(bytes.toPrecision(2)));

export const getMeanings = () => settingsRequest<Meanings>('previews/choices?numbers=true');

/** The previews of one photo in every quality with a name, and in `quality`. `not` names photos that were shown already. */
export const makeSamples = (csrfToken: string, format: Format, photo: { asset_id?: string; not?: string[]; quality?: Quality }) =>
  settingsRequest<Samples>('previews/samples', { method: 'POST', csrfToken, body: { format, ...photo } });
