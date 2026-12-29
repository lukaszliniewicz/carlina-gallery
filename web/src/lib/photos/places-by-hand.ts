import { locale } from '../text';

let countries: Intl.DisplayNames | undefined;

export const countryName = (code: string) => (countries ??= new Intl.DisplayNames([locale], { type: 'region' })).of(code) ?? code;

/** A position as people copy it from a map: latitude first, both in degrees. */
export function positionIn(text: string): { latitude: number; longitude: number } | undefined {
  const parts = /^\(?(-?\d{1,2}(?:\.\d+)?)[°\s]*[,;\s]\s*(-?\d{1,3}(?:\.\d+)?)°?\)?$/.exec(text);
  if (!parts) return undefined;
  const [latitude, longitude] = [Number(parts[1]), Number(parts[2])];
  return Math.abs(latitude) <= 90 && Math.abs(longitude) <= 180 ? { latitude, longitude } : undefined;
}
