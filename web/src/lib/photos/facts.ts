import { locale, t } from '../text';
import type { Details } from './api';

const number = (value: number, digits = 1) => value.toLocaleString(locale, { maximumFractionDigits: digits });

/** 8.1 MB */
export function fileSize(bytes: number): string {
  if (bytes < 1000 * 1000) return `${number(Math.max(1, bytes / 1000), 0)} kB`;
  return bytes < 1000 ** 3 ? `${number(bytes / 1000 ** 2)} MB` : `${number(bytes / 1000 ** 3)} GB`;
}

/** Makers often put their name into the name of the model as well. */
export function cameraName({ make = '', model = '' }: NonNullable<Details['camera']>): string {
  const [maker] = make.split(' ');
  return maker && model.toLowerCase().startsWith(maker.toLowerCase()) ? model : `${make} ${model}`.trim();
}

/** 24 mm, f/2.8, 1/250 s, ISO 200 */
export function cameraSettings({ focal_length, aperture, exposure, iso }: NonNullable<Details['camera']>): string {
  return [
    focal_length && `${number(focal_length)} mm`,
    aperture && `f/${number(aperture)}`,
    exposure && `${exposure < 0.3 ? `1/${number(1 / exposure, 0)}` : number(exposure)} s`,
    iso && `ISO ${iso}`
  ].filter(Boolean).join(', ');
}

/** 12 MP, 4032 × 3024, 8.1 MB */
export function measures({ width, height }: { width: number; height: number }, bytes?: number): string {
  const pixels = (width * height) / 1000 ** 2;
  return [pixels >= 1 && `${number(pixels, 0)} MP`, width > 0 && t.photo.size(width, height), bytes && fileSize(bytes)].filter(Boolean).join(', ');
}
